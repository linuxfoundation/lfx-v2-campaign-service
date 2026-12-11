// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package twitter is a Go port of the X (Twitter) Ads platform client. It
// implements OAuth 1.0a (HMAC-SHA1) request signing and the
// campaign -> line_item -> promoted_tweet creation flow against the X Ads API.
//
// Credentials and account configuration are injected via NewClient; this
// package never reads environment variables or touches the database. In
// production the credentials come from a decrypted stored connection.
package twitter

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1" //nolint:gosec // OAuth 1.0a mandates HMAC-SHA1; not used for security hashing.
	"encoding/base64"
	"encoding/hex"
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
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/identityjson"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/nameedition"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/nameregion"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/utm"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/redact"
)

// ---------------------------------------------------------------------------
// Constants (mirror twitter.constants.ts + shared constants)
// ---------------------------------------------------------------------------

const (
	// DefaultBaseURL is the X Ads API origin. Mirrors TWITTER_ADS_BASE_URL.
	DefaultBaseURL = "https://ads-api.x.com"
	// DefaultAPIVersion mirrors TWITTER_ADS_API_VERSION.
	DefaultAPIVersion = "12"
	// AdsManagerURL mirrors TWITTER_ADS_MANAGER_URL.
	AdsManagerURL = "https://ads.x.com"

	// requestTimeout mirrors TWITTER_REQUEST_TIMEOUT_MS.
	requestTimeout = 30 * time.Second
	// minStartLead is the minimum lead time a line-item start must have over "now" at
	// validation. The line-item POST (which enforces X's future-start rule) runs only
	// AFTER account verification, two lookups, the campaign POST, and pacing/retries —
	// the orchestrator allows the whole call up to providerCallTimeout (2m). Requiring
	// the start to be at least this far ahead ensures it is still in the future by the
	// time the line-item POST happens (so a create started just before UTC midnight
	// can't cross midnight and leave the orphan this check exists to prevent). Sized
	// above that 2m budget with margin.
	minStartLead = 5 * time.Minute
	// writeDelay mirrors TWITTER_API_WRITE_DELAY_MS (1 write req/sec).
	writeDelay = 1 * time.Second
	// maxBudgetUsd caps the budget well below the int64 micro-unit overflow
	// threshold (int64 max / 1e6 ≈ 9.2e12) so the ×1e6 conversion in
	// toMicroCurrency can never wrap to a negative value. Mirrors the reddit
	// client's redditMaxBudgetUSD.
	maxBudgetUsd = 1_000_000_000.0
	// maxEventNameLen bounds the event name folded into campaign / line-item
	// names, guarding against unbounded input producing oversized API payloads.
	maxEventNameLen = 200
	// maxProjectLen bounds the project name folded into the campaign name. Like
	// EventName, Project is caller-supplied and otherwise unbounded, so it is
	// trimmed and length-capped before composition.
	maxProjectLen = 200
	// maxEntityNameLen is X's hard limit on a campaign / line-item entity name.
	// The composed name (event + project + fixed template) can exceed this even
	// when EventName and Project are individually within bounds, so the FINAL
	// composed names are validated against this rune limit before any create call.
	maxEntityNameLen = 255
	// retryMax mirrors TWITTER_API_RETRY_MAX.
	retryMax = 3
	// maxRetryWait caps how long a single 429 backoff will sleep. X rate-limit
	// windows can be far longer than a request is willing to wait; if the
	// server-declared reset exceeds this cap we abort with the rate-limit error
	// instead of sleeping pointlessly (and a hostile huge reset can't hang us).
	maxRetryWait = 90 * time.Second
	// maxResponseBody bounds how much of any response body is read into memory,
	// guarding against a hostile/oversized reply while comfortably exceeding any
	// normal X Ads response or error envelope.
	maxResponseBody = 1 << 20 // 1 MiB
	// maxTweetWeightedChars is X's per-Tweet character cap.
	maxTweetWeightedChars = 280
	// maxTweetRawBytes bounds the RAW size of the composed tweet, which the weighted
	// cap above does not: a URL weighs a fixed 23 no matter how long it actually is,
	// so a single multi-kilobyte link passes the 280 check and is then percent-encoded
	// into the tweet-create request URI, where an oversized URI is rejected by X or an
	// intermediary — after the campaign and line item have been created.
	//
	// It is set far above any real tweet on purpose. The two directions of error are
	// not symmetric here either: this bound exists to catch an absurd input, so it must
	// not be tight enough to refuse copy X would have accepted. 280 weighted characters
	// of 4-byte runes is 1120 bytes even before URLs, so 8 KiB cannot be reached by any
	// legitimate brief and is still two orders of magnitude below a URI limit.
	maxTweetRawBytes = 8 << 10 // 8 KiB
	// tcoURLWeight is the fixed weight X counts ANY http/https URL as, regardless
	// of its actual length (every URL is wrapped to a t.co link at post time).
	// Counting a UTM-decorated registration URL at its raw rune length would
	// reject copy X would accept — a registration URL alone is easily 120+ runes
	// once utm_* params are appended — so authored tweet text is weighted using
	// this constant for any embedded URL rather than counted verbatim.
	tcoURLWeight = 23
)

// ---------------------------------------------------------------------------
// Injected configuration
// ---------------------------------------------------------------------------

// Credentials holds the OAuth 1.0a user-context credentials required for all
// X Ads API write operations. These are injected, never read from the
// environment.
type Credentials struct {
	ConsumerKey       string
	ConsumerSecret    string
	AccessToken       string
	AccessTokenSecret string
}

// AccountConfig identifies the ads account and its funding instrument.
type AccountConfig struct {
	AccountID           string
	FundingInstrumentID string
}

// Client is an X Ads API client. It is safe for concurrent use by multiple
// goroutines, and one instance SHOULD be shared by every caller working against
// the same X ads account.
//
// Sharing is not merely permitted, it is what makes the pacing correct. The X Ads
// API enforces a 1 write-request-per-second limit PER ACCOUNT, and this client
// honors it by serializing its own write requests behind pacer.mu and spacing them
// writeDelay apart (see pace). That budget is a property of the ACCOUNT, so it can
// only be enforced by the object every caller for that account shares: two clients
// built for one account each pace themselves independently and together issue ~2
// writes/sec, breaching the documented limit. Reads do not spend the WRITE budget,
// so they are deliberately left unserialized by this pacer. That is not a claim that
// X does not rate-limit reads at all — its read endpoints have their own limit
// windows, which the shared 429 backoff in doRequestAbs handles for GETs exactly as
// it does for writes.
//
// The pacing bound is per AD ACCOUNT within the process when the client is built
// WithAccountPacers (the dispatcher always does): every client for one account, whichever
// project's connection built it, shares that account's pacer. A client built without a
// registry paces privately. Replicas do not share pacers; see the scope note at pace.
type Client struct {
	creds   Credentials
	account AccountConfig

	baseURL    string
	apiVersion string
	httpClient *http.Client

	// nonceFn and timeFn are injectable for deterministic testing of the
	// OAuth signature. Production code uses the crypto/rand + wall-clock
	// defaults installed by NewClient.
	nonceFn func() string
	timeFn  func() time.Time

	// writeDelay is the minimum spacing between two write requests issued through
	// this client (Twitter allows ~1 write/sec). Injectable so tests can set it to
	// 0 rather than incurring real per-request sleeps; defaults to the writeDelay
	// const. Written once at construction and only read afterwards.
	writeDelay time.Duration

	// pacer implements the write pacer: pacer.next is the earliest instant at which the next
	// write may be issued; pace holds pacer.mu across its wait so that concurrent writers queue
	// rather than all observing the same deadline and waking together.
	//
	// The state is what makes the delay a RATE bound instead of a per-call-site
	// sleep. The previous implementation slept writeDelay unconditionally before
	// each write, which bounds the rate only when one goroutine owns the client
	// for the whole flow: N concurrent dispatches sharing a client each slept in
	// parallel and then issued their writes at the same instant, so the observed
	// rate was N/sec while every individual call still "paced". Tracking the next
	// permitted instant makes the bound hold for any number of concurrent callers.
	//
	// It is the ACCOUNT's pacer when the client was built WithAccountPacers (the dispatcher
	// always does), shared by every client for that ad account in the process; otherwise a
	// private one. Set once in NewClient.
	pacer  *writePacer
	pacers *AccountPacers

	// onAdmit, when set, is called by pace with the admitting caller's context and the
	// instant it was cleared to write, while pacer.mu is still held. Test-only
	// observation hook, and it takes the ctx for the same reason it exists at all:
	// anything sampled AFTER pace returns cannot distinguish a caller admitted while
	// live whose context died a moment later from one admitted with a context already
	// dead. Both order and liveness have to be observed at the reservation itself.
	// Never set in production.
	onAdmit func(context.Context, time.Time)

	// onPaceWait, when set, is called by pace immediately BEFORE it sleeps out a
	// reservation, with the waiting caller's context and the remaining wait, while
	// pacer.mu is still held. onAdmit's sibling and its complement: onAdmit fires once
	// the wait is over, so it cannot be used to act DURING the window a caller is
	// parked in.
	//
	// That window is the only place some behaviour is observable — a cancellation
	// between two writes has to land inside it, and a test that arranges that with a
	// sleep is asserting on a race it can lose silently. Firing here makes the same
	// window an ordinary synchronous callback. Never set in production.
	onPaceWait func(context.Context, time.Duration)

	// Account monitor state (monitor.go). statsFileHosts is the https host allowlist for
	// stats-job result files and the two caps bound a download; NewClient sets the production
	// values, and only in-package tests change them (withStatsFileHosts, withStatsFileCaps).
	statsFileHosts           []string
	statsFileCompressedCap   int64
	statsFileDecompressedCap int64

	// audiencePollInterval is the wait between two job-status reads in GetAudienceInsights
	// (audience.go). NewClient sets defaultAudiencePollInterval; only in-package tests lower it
	// (withAudiencePollInterval).
	audiencePollInterval time.Duration

	// tzMu guards the account timezone AccountTimezone caches for accountTimezoneCacheFor.
	// tzCurrency is the account currency read by the same GET, cached with it ("" when that read
	// did not yield a trusted one — see readAccountTimezone).
	tzMu       sync.Mutex
	tzLoc      *time.Location
	tzCurrency string
	tzAt       time.Time

	// Creative image upload (media.go). uploadBaseURL is the X API v2 origin that serves media
	// upload (WithMediaUploadBaseURL); mediaChunkSize and mediaPollCap are production constants
	// that only in-package tests change.
	uploadBaseURL  string
	mediaChunkSize int
	mediaPollCap   time.Duration
	// mediaLocks serializes ensureImageMedia per (account, image); see pacer.go.
	mediaLocks *mediaLocks
}

// Option customizes a Client at construction time.
type Option func(*Client)

// noFollow is the CheckRedirect policy for every client this package uses: it
// returns http.ErrUseLastResponse so the client does NOT follow redirects and
// hands the 3xx response back to the request layer, where a non-2xx status is
// surfaced as an error. The X Ads API returns JSON directly and never legitimately
// 3xx-redirects these calls; not following keeps outcome classification sound — a
// redirect can't carry an already-sent mutating POST to a different target (and,
// with OAuth 1.0a, a followed redirect would resend a request signed for the
// original URL to a different one). Shared by the built-in client and the caller-
// supplied-client enforcement in NewClient. Mirrors the reddit/googleads clients.
func noFollow(_ *http.Request, _ []*http.Request) error {
	return http.ErrUseLastResponse
}

// WithBaseURL overrides the API base URL (default DefaultBaseURL). Trailing
// slashes are trimmed so accountURL never produces a double-slash path (e.g.
// "https://ads-api.x.com/" + "/12/..." -> "//12/..."), which would be signed
// and sent verbatim and could break signature verification if the server
// normalizes the path differently than the client.
func WithBaseURL(u string) Option {
	return func(c *Client) { c.baseURL = strings.TrimRight(u, "/") }
}

// WithAPIVersion overrides the API version segment (default DefaultAPIVersion).
func WithAPIVersion(v string) Option { return func(c *Client) { c.apiVersion = v } }

// WithHTTPClient overrides the underlying *http.Client (default has a 30s
// timeout). A nil client is ignored so the option can't produce an unusable
// Client whose httpClient.Do would panic.
func WithHTTPClient(h *http.Client) Option {
	return func(c *Client) {
		if h != nil {
			c.httpClient = h
		}
	}
}

// WithWriteDelay overrides the inter-write pacing delay. A zero (or negative)
// value disables the pacing sleep entirely — useful in tests to avoid real
// per-request sleeps.
func WithWriteDelay(d time.Duration) Option { return func(c *Client) { c.writeDelay = d } }

// WithClock overrides the client's clock (default time.Now), matching the WithClock option the
// googleads, linkedin, meta and microsoft clients expose. It drives everything this client
// derives from "now": the OAuth timestamp, the 429 reset arithmetic, the write pacer's
// reservations, the metrics windows and the account monitor's stats-job window (monitor.go).
// A nil func is ignored so the option cannot produce a client that panics on its first call.
func WithClock(now func() time.Time) Option {
	return func(c *Client) {
		if now != nil {
			c.timeFn = now
		}
	}
}

// NewClient constructs a Client from injected credentials and account config.
func NewClient(creds Credentials, account AccountConfig, opts ...Option) *Client {
	// Normalize the account identifiers once, on the way in, so every method uses
	// the cleaned values. A stored connection can persist a padded id (" acc1 ");
	// left untrimmed it would validate non-empty yet corrupt the account path and
	// the funding_instrument_id param (a space-containing path/param guarantees an
	// API rejection). Trimming here keeps the trimmed value the one that is BOTH
	// validated non-empty AND sent in every request path/param.
	account.AccountID = strings.TrimSpace(account.AccountID)
	account.FundingInstrumentID = strings.TrimSpace(account.FundingInstrumentID)
	c := &Client{
		creds:      creds,
		account:    account,
		baseURL:    DefaultBaseURL,
		apiVersion: DefaultAPIVersion,
		httpClient: &http.Client{Timeout: requestTimeout, CheckRedirect: noFollow},
		nonceFn:    defaultNonce,
		timeFn:     time.Now,
		writeDelay: writeDelay,

		statsFileHosts:           []string{statsFileHost},
		statsFileCompressedCap:   defaultStatsFileCompressedCap,
		statsFileDecompressedCap: defaultStatsFileDecompressedCap,
		audiencePollInterval:     defaultAudiencePollInterval,

		uploadBaseURL:  DefaultMediaUploadBaseURL,
		mediaChunkSize: defaultMediaChunkSize,
		mediaPollCap:   defaultMediaPollCap,
	}
	for _, o := range opts {
		o(c)
	}
	if c.pacers != nil && c.account.AccountID != "" {
		c.pacer = c.pacers.forAccount(c.baseURL + "\x00" + c.account.AccountID)
	} else {
		c.pacer = &writePacer{}
	}
	// The Media Library find-or-upload locks follow the pacer, under the same gate: shared
	// through the registry when the client has one AND an account id, so every client for the
	// account serializes on them, else private (media.go).
	if c.pacers != nil && c.account.AccountID != "" {
		c.mediaLocks = c.pacers.forMedia()
	} else {
		c.mediaLocks = newMediaLocks()
	}
	// Enforce the no-follow redirect policy UNCONDITIONALLY on whatever client ended
	// up on c.httpClient — INCLUDING one supplied via WithHTTPClient. Following a
	// redirect would carry an already-sent mutating POST to a different target (and
	// resend an OAuth-1.0a request signed for the original URL), so no-follow is a
	// correctness requirement, not a default.
	//
	// Build a FRESH *http.Client rather than value-copying the caller's: an
	// http.Client must not be copied after first use (a value copy duplicates its
	// internal mutex while sharing the request-cancellation map, so concurrent use
	// of the caller's client and our copy can race). Carry over only the exported,
	// reusable fields (Transport, Jar, Timeout) and set our own CheckRedirect. The
	// caller's client is never mutated and is safe to keep using elsewhere.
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
// OAuth 1.0a — HMAC-SHA1 signing
// ---------------------------------------------------------------------------

// percentEncode implements RFC 3986 percent-encoding as required by OAuth 1.0a.
// It mirrors the TS percentEncode (encodeURIComponent + escaping !'()*).
func percentEncode(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') ||
			(c >= '0' && c <= '9') || c == '-' || c == '.' || c == '_' || c == '~' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// generateOAuthSignature computes the HMAC-SHA1 base64 signature over the
// OAuth 1.0a signature base string. Mirrors generateOAuthSignature in the TS.
// oauthParam is a single (name, value) pair fed into the OAuth 1.0a signature
// base string. It exists so multi-valued query parameters (e.g. a=1&a=2) can be
// represented — a map[string]string would silently collapse them to one value
// and produce an invalid signature (RFC 5849 §3.4.1.3.2 requires EVERY value be
// included).
type oauthParam struct{ name, value string }

func generateOAuthSignature(method, u string, params map[string]string, extraPairs []oauthParam, consumerSecret, tokenSecret string) string {
	// OAuth 1.0a (RFC 5849 §3.4.1.3.2) normalizes parameters by their
	// PERCENT-ENCODED name, breaking ties on the percent-encoded value — not by
	// the raw key. Sorting raw keys is wrong: e.g. "c@" encodes to "c%40" and
	// must sort BEFORE "c2" because '%' (0x25) < '2' (0x32), yet raw '@' (0x40)
	// sorts AFTER '2'. Encode first, then sort by (name, value) as a TUPLE.
	//
	// Sorting the joined "name=value" string is ALSO wrong: it misorders when one
	// encoded name is a prefix of another. Names "a" and "a1" must order a < a1,
	// but "a1=<v>" sorts BEFORE "a=<v>" on the joined form because '1' (0x31) <
	// '=' (0x3D). Compare names first, then values as a tiebreak.
	type encodedPair struct{ name, value string }
	pairs := make([]encodedPair, 0, len(params)+len(extraPairs))
	for k, v := range params {
		pairs = append(pairs, encodedPair{percentEncode(k), percentEncode(v)})
	}
	// extraPairs carries multi-valued query params (and any param whose key also
	// appears in params, e.g. a repeated query key); all values must be signed.
	for _, p := range extraPairs {
		pairs = append(pairs, encodedPair{percentEncode(p.name), percentEncode(p.value)})
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].name != pairs[j].name {
			return pairs[i].name < pairs[j].name
		}
		return pairs[i].value < pairs[j].value
	})
	parts := make([]string, 0, len(pairs))
	for _, p := range pairs {
		parts = append(parts, p.name+"="+p.value)
	}
	paramString := strings.Join(parts, "&")

	baseString := strings.ToUpper(method) + "&" + percentEncode(u) + "&" + percentEncode(paramString)
	signingKey := percentEncode(consumerSecret) + "&" + percentEncode(tokenSecret)

	mac := hmac.New(sha1.New, []byte(signingKey))
	mac.Write([]byte(baseString))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// buildOAuthHeader builds the "Authorization: OAuth ..." header for a request.
// Query parameters present on rawURL are folded into the OAuth 1.0a signature
// base string (X Ads create calls carry their params on the query string).
// bodyParams is retained for callers that sign extra form params; callers here
// pass nil since no request carries a body.
func (c *Client) buildOAuthHeader(method, rawURL string, bodyParams map[string]string) (string, error) {
	oauthParams := map[string]string{
		"oauth_consumer_key":     c.creds.ConsumerKey,
		"oauth_nonce":            c.nonceFn(),
		"oauth_signature_method": "HMAC-SHA1",
		"oauth_timestamp":        strconv.FormatInt(c.timeFn().Unix(), 10),
		"oauth_token":            c.creds.AccessToken,
		"oauth_version":          "1.0",
	}

	// allParams = oauthParams + bodyParams + query params, used only for signing.
	allParams := make(map[string]string, len(oauthParams)+len(bodyParams))
	for k, v := range oauthParams {
		allParams[k] = v
	}
	for k, v := range bodyParams {
		allParams[k] = v
	}

	parsed, err := url.Parse(rawURL)
	if err != nil {
		return "", fmt.Errorf("parse url %q: %w", rawURL, err)
	}
	// Every query (name, value) pair must be folded into the signature base
	// string — including repeated keys (a=1&a=2). Collapsing to a single value
	// per key would silently sign the wrong request. Collected as a slice so
	// duplicate values survive to generateOAuthSignature's (name, value) sort.
	var queryPairs []oauthParam
	for k, vs := range parsed.Query() {
		for _, v := range vs {
			queryPairs = append(queryPairs, oauthParam{name: k, value: v})
		}
	}

	// Base URL for signing excludes the query string (origin + path) and MUST be
	// normalized per RFC 5849 §3.4.1.2: the scheme and host are lowercased and a
	// port equal to the scheme's default (80 for http, 443 for https) is omitted.
	// WithBaseURL accepts any valid URL, so an input like "HTTPS://ADS-API.X.COM:443"
	// would otherwise be signed verbatim and X would reject the signature. Only the
	// base STRING is normalized here; the actual request still targets parsed as-is.
	signingURL := normalizeSigningURL(parsed)
	oauthParams["oauth_signature"] = generateOAuthSignature(method, signingURL, allParams, queryPairs, c.creds.ConsumerSecret, c.creds.AccessTokenSecret)

	keys := make([]string, 0, len(oauthParams))
	for k := range oauthParams {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, percentEncode(k)+"=\""+percentEncode(oauthParams[k])+"\"")
	}
	return "OAuth " + strings.Join(parts, ", "), nil
}

// normalizeSigningURL returns the RFC 5849 §3.4.1.2 normalized origin+path used
// in the OAuth 1.0a signature base string: scheme and host lowercased, and the
// port dropped when it is the scheme's default (http:80 / https:443). A
// non-default port is preserved. The query string is excluded (its params are
// signed separately). This is applied ONLY to the value fed into the base
// string; the request itself still goes to the un-normalized URL.
func normalizeSigningURL(u *url.URL) string {
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	// Re-bracket an IPv6 literal: Hostname() strips the brackets, but a URI
	// authority requires them (e.g. "[::1]"), otherwise the host and any ":port"
	// below would be ambiguous and the base-string authority wouldn't match the
	// request URI.
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	port := u.Port()
	// Omit the port when it matches the scheme default; keep it otherwise.
	if port != "" && (scheme != "http" || port != "80") && (scheme != "https" || port != "443") {
		host = host + ":" + port
	}
	// Use EscapedPath(), not the decoded u.Path: the request is sent with the
	// escaped path, so signing the decoded form (e.g. "/proxy/twitter" for a base
	// path "/proxy%2Ftwitter") would produce a signature the verifier — which
	// reconstructs the escaped request URI — rejects.
	return scheme + "://" + host + u.EscapedPath()
}

func defaultNonce() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		// crypto/rand should not fail; fall back to a timestamp-derived value.
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return hex.EncodeToString(b)
}

// ---------------------------------------------------------------------------
// HTTP helper
// ---------------------------------------------------------------------------

// apiResponse is the loose envelope returned by X Ads endpoints.
type apiResponse struct {
	// Data is the raw `data` value. It is nil ONLY when the field was ABSENT: an
	// explicit `"data":null` decodes to the four literal bytes `null` (non-nil,
	// len 4), so a nil or length check CANNOT distinguish absent from null from an
	// empty `[]`. A caller that must tell "no result set" from "an intentionally
	// empty one" therefore decodes first and inspects the DECODED value — both
	// absent and null leave a slice nil, while a present `[]` yields a non-nil
	// empty slice. ListAdAccounts (accounts.go) is the caller that needs that
	// distinction and makes it that way.
	Data json.RawMessage `json:"data"`
	// NextCursor is set on cursor-paginated list endpoints (campaigns,
	// line_items). Empty when there are no further pages.
	NextCursor string `json:"next_cursor"`
	// NextCursorPresent reports whether the `next_cursor` KEY appeared in the body at
	// all, which NextCursor alone cannot express: X documents exhaustion as an explicit
	// null ("If less than count entities are returned in the current page of the result
	// set, the next_cursor value will be null"), and both a null and an absent field
	// decode to "".
	//
	// It matters wherever ending the walk would otherwise be asserted on a body that
	// never supplied the field X's contract says it carries. Both current readers are
	// such a case, for different reasons: ListAdAccounts owes EVERY account or an error,
	// so a missing cursor must not terminate the enumeration; findByName's "not found" is
	// a claim the caller acts on with a create POST, so it must not rest on one either.
	//
	// The discriminator in findByName is PAGE FULLNESS, not the page cap. X documents a
	// short page as conclusively last on its own evidence, while a FULL page owes a cursor
	// — so an absent cursor on a full page is unknowable and must error. The page cap
	// cannot stand in for that check: it is only reachable while a non-empty cursor keeps
	// arriving, which is exactly the case an absent cursor is not.
	NextCursorPresent bool `json:"-"`
	// NextCursorNull reports whether the `next_cursor` key held a literal JSON `null`, as
	// distinct from an empty string. NextCursor alone cannot express the difference —
	// `null` and `""` both decode to "" — and NextCursorPresent cannot either, since both
	// are present.
	//
	// The distinction is the one X's contract actually draws. Termination is documented as
	// an explicit null ("If less than count entities are returned in the current page of
	// the result set, the next_cursor value will be null"); `""` is not a value the
	// documentation ever ascribes a meaning to. Treating it as exhaustion means a
	// malformed body ends the walk and returns the accounts gathered so far AS A COMPLETE
	// LIST — the same false-absence defect the `data` guard prevents, arriving through the
	// pagination door, and invisible to the user because a truncated account picker looks
	// exactly like a full one.
	//
	// Consulted by ListAdAccounts, for the same reason NextCursorPresent is: its contract
	// is that it returns EVERY account or an error, so `""` — a value X's documentation
	// never ascribes a meaning to — must not be read as exhaustion.
	//
	// Both cursor walks consult it through cursorVerdict, which is the single place the
	// three shapes (absent / empty / null) are turned into a decision. They differ only in
	// whether the page is conclusive on its own evidence — a short page is, under X's
	// documented rule — not in how they read the cursor itself.
	NextCursorNull bool `json:"-"`
	// raw is the undecoded 2xx body the envelope was decoded FROM, set by doRequestAbsCounted.
	// Unexported, so encoding/json neither fills nor emits it. It exists for the adoption read
	// (GetCampaign), which must refuse an ENVELOPE that decodes with silent substitution —
	// `{"data":{A},"data":{B}}` is resolved last-wins into Data, so a guard over Data alone never
	// sees the duplicate. Every other caller ignores it.
	raw []byte
}

// cursorOutcome is what a page's next_cursor field says about whether more pages exist.
type cursorOutcome int

const (
	// cursorMore: a usable cursor was returned; another page must be fetched.
	cursorMore cursorOutcome = iota
	// cursorExhausted: X's documented end-of-results signal, an explicit null.
	cursorExhausted
	// cursorUnknowable: the field is absent, or present but an empty string. Neither is a
	// shape X's contract ascribes a meaning to, so the walk cannot conclude anything from
	// it and the CALLER must decide whether that is fatal.
	cursorUnknowable
)

// cursorVerdict classifies a page's next_cursor into the three outcomes above.
//
// It exists so the two cursor walks in this package cannot drift apart. They had already
// drifted once, in precisely the way a shared reader prevents: ListAdAccounts rejected both an
// absent cursor and a present-but-empty one, while findByName's guard tested only
// !NextCursorPresent — so a full page carrying `"next_cursor":""` was PRESENT, skipped the
// guard, fell through to the empty-string check and was reported as a genuine not-found. The
// caller answers a not-found with a create POST, so the divergence duplicated live campaigns.
//
// The classification is deliberately not a policy. It says what the body SAID, and each walk
// applies its own rule to cursorUnknowable, because the two have genuinely different evidence
// available: ListAdAccounts owes every account and can never accept it, while findByName may
// still conclude from a SHORT page under X's documented rule that a page below `count` is the
// last one. Folding that difference in here would either make the accounts walk too permissive
// or break find-or-create for every ordinary small account.
func cursorVerdict(r *apiResponse) cursorOutcome {
	switch {
	case !r.NextCursorPresent:
		return cursorUnknowable
	case r.NextCursorNull:
		return cursorExhausted
	case r.NextCursor == "":
		// Present, not null, and empty. X documents exhaustion as an explicit null and
		// never gives `""` a meaning, so this is not a body that said the walk is done.
		return cursorUnknowable
	default:
		return cursorMore
	}
}

// UnmarshalJSON decodes the envelope and additionally records whether `next_cursor` was
// present as a KEY. encoding/json cannot express key-presence on a plain string field, and
// a pointer would change NextCursor's type for every existing caller; this keeps the
// decoded value identical and adds the one bit that absence carries.
func (r *apiResponse) UnmarshalJSON(b []byte) error {
	// A distinct type breaks the recursion into this method.
	type envelope apiResponse
	var e envelope
	if err := json.Unmarshal(b, &e); err != nil {
		return err
	}
	// Decode a second time into a key-presence map. The first pass decodes into a
	// STRUCT, so it has already rejected every valid-JSON non-object that could carry
	// no key — a bare array, string, number or bool all fail there and return above,
	// never reaching this probe. The only non-object that gets this far is a literal
	// `null`, which both passes accept and which leaves the map nil, so the presence
	// bit reads false. The error is therefore ignored rather than handled: it is not
	// reachable for a body the first pass accepted, and the conservative "no key
	// present" is the correct answer for the one body that does reach it.
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(b, &keys); err == nil {
		var raw json.RawMessage
		raw, e.NextCursorPresent = keys["next_cursor"]
		// The raw bytes are the only place the null/empty-string difference survives:
		// both decode to "" in the struct pass above. Compared against the literal
		// rather than decoded, because decoding is exactly what erases the distinction.
		e.NextCursorNull = e.NextCursorPresent && string(raw) == "null"
	}
	*r = apiResponse(e)
	return nil
}

// apiError is a non-2xx response from the X Ads API. It carries status/method/path
// so an error names exactly which call failed. The upstream body is deliberately
// NOT surfaced by Error(): an X Ads / proxy diagnostic body is untrusted and can
// reflect request material (a signed URL, a destination's secret query), and this
// error may be persisted into a campaign's Steps. Report status only. Mirrors the
// reddit/meta/googleads clients' apiError.
type apiError struct {
	StatusCode int
	Method     string
	Path       string
	// ErrorCodes carries X's machine-readable error codes from the response
	// envelope (`{"errors":[{"code":"..."}]}`), e.g. DUPLICATE_PROMOTABLE_ENTITY.
	// These are retained ONLY for internal classification (hasErrorCode) and are
	// deliberately NOT surfaced by Error(): the `code` field comes from an
	// untrusted response and nothing guarantees X (or an intercepting proxy)
	// confines it to a short enum token — a hostile or malformed body could place
	// secrets or a very large payload there. Rendering them into Error() would
	// re-open the exact body-leak channel this type exists to close, since the
	// stringified error is persisted into a campaign's Steps. See parseErrorCodes
	// for the bounds applied at parse time. Empty when the body wasn't a
	// recognizable X error envelope.
	ErrorCodes []string
	// errorParams carries the (code, parameter) pairs of the envelope's errors, bounded like
	// ErrorCodes and, like them, never rendered by Error(): read only to classify which request
	// parameter X refused. Unexported so reflection- or JSON-based logging cannot walk it.
	errorParams []xErrorParam
	// err optionally carries an underlying cause, set when the status is inferred
	// rather than read straight off a final response — today only when a 429's
	// retry backoff is cut short by context cancellation. Keeping the cause
	// attached (via Unwrap) lets callers still match errors.Is(err,
	// context.DeadlineExceeded) while the 429 status drives the ambiguity
	// classification. Deliberately NOT rendered by Error(): the status/method/path
	// line stays the stable, body-free string that gets persisted into Steps. It is
	// unexported for the reason transportError.err is: a clean Error() does not stop
	// reflection- or JSON-based logging from walking an exported field.
	err error
}

// Unwrap exposes the cause behind an inferred status (see err) so errors.Is/As can
// still reach it. Nil for the ordinary response-derived case.
func (e *apiError) Unwrap() error { return e.err }

// UpstreamStatus implements domain.UpstreamStatusCarrier: the HTTP status the platform
// answered with, and nothing else from the response — so the async create job can report it
// (issue #208) without any path that could reach the body.
func (e *apiError) UpstreamStatus() int { return e.StatusCode }

func (e *apiError) Error() string {
	// Deliberately DO NOT include e.ErrorCodes (or any body-derived text): the
	// upstream response is untrusted and can reflect request material (a signed
	// URL, a destination's secret query) or arbitrary proxy diagnostics. Codes are
	// retained on the struct for internal classification (hasErrorCode) but are
	// never surfaced when the error is stringified into Steps / returned to a
	// caller / logged. Report only method, path, and status. Mirrors the
	// reddit/meta/googleads clients' apiError.
	return fmt.Sprintf("x ads api %s %s -> %d", e.Method, e.Path, e.StatusCode)
}

// hasErrorCode reports whether the apiError carries the given X error code.
func (e *apiError) hasErrorCode(code string) bool {
	for _, c := range e.ErrorCodes {
		if strings.EqualFold(c, code) {
			return true
		}
	}
	return false
}

// errCodeDuplicatePromotableEntity is X's error code when a tweet is already
// promoted (possibly by a different line item). See isDuplicatePromotedTweetErr.
const errCodeDuplicatePromotableEntity = "DUPLICATE_PROMOTABLE_ENTITY"

// xErrorEnvelope is the X Ads error body shape: {"errors":[{"code":"...", "parameter":"...",
// ...}]}. message is intentionally NOT captured — only the machine-readable code and the
// parameter it names are retained (see apiError.ErrorCodes and apiError.errorParams).
type xErrorEnvelope struct {
	Errors []struct {
		Code      string `json:"code"`
		Parameter string `json:"parameter"`
	} `json:"errors"`
}

// xErrorParam is one error's (code, parameter) pair, kept so a caller can classify WHICH
// request parameter X refused rather than inferring it from a code alone. The X Ads error
// reference (https://docs.x.com/x-ads-api/fundamentals/error-codes-and-responses) documents
// "parameter" alongside "code" on an INVALID_PARAMETER error.
type xErrorParam struct {
	Code      string
	Parameter string
}

// parseErrorParams extracts the (code, parameter) pairs of a non-2xx body under the same
// bounds as parseErrorCodes: an entry with an empty or over-long code or parameter is dropped,
// and at most maxRetainedErrorCodes are kept.
func parseErrorParams(body []byte) []xErrorParam {
	if len(body) == 0 {
		return nil
	}
	var env xErrorEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return nil
	}
	var out []xErrorParam
	for _, e := range env.Errors {
		if e.Code == "" || len(e.Code) > maxErrorCodeCodeLength || e.Parameter == "" || len(e.Parameter) > maxErrorCodeCodeLength {
			continue
		}
		out = append(out, xErrorParam{Code: e.Code, Parameter: e.Parameter})
		if len(out) >= maxRetainedErrorCodes {
			break
		}
	}
	return out
}

// Bounds on the internally-retained error codes. Even though codes are never
// surfaced by Error() (see apiError.Error), they are parsed from an untrusted
// body — so we defensively cap how much of it we hold onto for classification. A
// genuine X error code (e.g. DUPLICATE_PROMOTABLE_ENTITY) is a short screaming-
// snake token well under this length; anything longer isn't an enum code and is
// dropped rather than retained.
const (
	maxRetainedErrorCodes  = 16
	maxErrorCodeCodeLength = 128
)

// parseErrorCodes extracts X's error codes from a non-2xx body, ignoring anything
// that isn't a recognizable envelope. Returns nil on a malformed/absent body.
// Over-long values and codes beyond maxRetainedErrorCodes are dropped: these are
// used only for enum classification (hasErrorCode), never surfaced, so bounding
// them prevents a hostile body from being persisted even internally.
func parseErrorCodes(body []byte) []string {
	if len(body) == 0 {
		return nil
	}
	var env xErrorEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return nil
	}
	var codes []string
	for _, e := range env.Errors {
		if e.Code == "" || len(e.Code) > maxErrorCodeCodeLength {
			continue
		}
		codes = append(codes, e.Code)
		if len(codes) >= maxRetainedErrorCodes {
			break
		}
	}
	return codes
}

// transportError wraps a round-trip failure that happened AFTER the request was
// plausibly sent (mid-flight timeout, EOF, reset), OR a failure to read/decode a
// 2xx response: the server may or may not have processed the request, so the
// outcome is AMBIGUOUS. A pre-send failure (request build, pre-connect dial — see
// isPreSendDialError) is NOT wrapped as transportError. Mirrors the sibling
// clients.
type transportError struct {
	Method string
	Path   string
	// err is UNEXPORTED on purpose, and the lowercase is doing real work rather than
	// expressing taste. It holds the *url.Error out of http.Client.Do, which carries
	// the full request URL, and a clean Error() only closes the channel that renders
	// this struct as a string. Reflection- and JSON-based logging walks EXPORTED
	// fields and never calls Error() at all, so an exported cause hands the URL
	// straight back to the first structured logger that touches one of these. Unwrap
	// below keeps errors.Is/As reaching the cause, which is the access that is
	// actually needed.
	err error
}

func (e *transportError) Error() string {
	// Render only method/path + a SAFE description of the cause. Err from
	// httpClient.Do is typically a *url.Error whose String()/%v embeds the full
	// request URL (a create URL can carry request material / a destination's secret
	// query), and this string is copied into PromotedTweetWarning and persisted
	// Steps — so surfacing the raw error would leak the URL. safeTransportCause
	// strips a *url.Error down to its underlying cause (timeout/EOF/reset) with no
	// URL. Mirrors the apiError body-suppression discipline.
	return fmt.Sprintf("x ads api %s %s: %s", e.Method, e.Path, safeTransportCause(e.err))
}

func (e *transportError) Unwrap() error { return e.err }

// errRequestContextAlreadyDone marks a request this client never attempted because the
// CALLER's context was already cancelled or past its deadline when doRequestAbs was entered.
//
// It is attached at THAT check and nowhere else. A context error observed any later — out of
// http.Client.Do, or on a retry attempt after the first — can land with bytes already on the
// wire, and this marker's whole value is that it PROVES the failing request never left this
// process. Widening it to any context error would turn that proof into a guess.
//
// It mirrors googleads.errTokenContextAlreadyDone, which guards that client's token leg for the
// same reason. This client has no token leg — it signs each request with OAuth1 — so the entry
// to doRequestAbs is where the equivalent check belongs, and every X Ads call routes through it.
//
// It is deliberately NOT a preSendError: that type names a DIAL failure and carries the cause
// for safeTransportCause to strip a URL out of, and there is no URL and no dial here. It WRAPS
// the context error rather than replacing it, so errors.Is(err, context.Canceled) and
// context.DeadlineExceeded keep answering for every existing caller.
var errRequestContextAlreadyDone = errors.New("x ads api: the request was not attempted; the caller's context was already done")

// preSendError wraps a failure that clearly happened BEFORE the request was sent
// (DNS/connect-time dial failure — see isPreSendDialError): the outcome is DEFINITE
// (the request never reached X, so a mutation did not happen), unlike the ambiguous
// transportError. It exists so the pre-send branch renders URL-free like
// transportError: the wrapped cause is typically a *url.Error whose %v/String()
// embeds the full request URL, and this string is copied into PromotedTweetWarning
// and persisted Steps. Error() strips the URL via safeTransportCause; Unwrap()
// retains the real cause so errors.Is/errors.As (incl. isPreSendDialError) still
// match.
type preSendError struct {
	Method string
	Path   string
	// err is unexported for the reason transportError.err is — see there.
	err error
}

func (e *preSendError) Error() string {
	return fmt.Sprintf("x ads api %s %s: %s", e.Method, e.Path, safeTransportCause(e.err))
}

func (e *preSendError) Unwrap() error { return e.err }

// requestNotSentError is a failure while this client was still PREPARING a request — signing it
// (buildOAuthHeader) or building it (http.NewRequestWithContext) — so httpClient.Do never ran and
// nothing reached X. It carries ErrWriteNotSent, the marker every write caller and the dispatcher
// already read as "never transmitted", so such a failure is classified NOT_SENT rather than
// falling through to a REJECTED X never issued. It is not a preSendError, which names a DIAL
// failure; ProbeNotSent matches both.
//
// Error() renders the method, the caller's path label and the failed stage only: the cause of a
// URL parse failure embeds the full request URL, query included, and this text is copied into
// persisted Steps. Unwrap keeps the cause reachable for errors.Is/As.
//
// Both stages are deterministic in (method, URL), and the URL is fixed before doRequestAbs's retry
// loop, so a failure can only occur on the FIRST attempt: no earlier attempt of the same call has
// been transmitted when this is returned, and the claim needs no attempt guard.
type requestNotSentError struct {
	Method string
	Path   string
	stage  string
	// err is unexported for the reason transportError.err is — see there.
	err error
}

func (e *requestNotSentError) Error() string {
	return fmt.Sprintf("x ads api %s %s: %s failed, so the request was not sent", e.Method, e.Path, e.stage)
}

func (e *requestNotSentError) Unwrap() []error { return []error{ErrWriteNotSent, e.err} }

// safeTransportCause returns a URL-free description of a round-trip error, chosen from
// a FIXED vocabulary. It is an allowlist with a default-deny, not a peel-and-render, and
// it mirrors hubspot.safeCause and the microsoft client's equivalent — deliberately, so
// the three clients fail the same way under the same threat.
//
// An earlier revision peeled every *url.Error layer and then rendered the remaining
// cause with err.Error(). The peel is necessary — http.Client.Do wraps a RoundTripper's
// error in its own *url.Error whose text embeds the full request URL, and X puts create
// parameters in the query — but it is NOT SUFFICIENT, which is exactly what
// hubspot.safeCause's doc comment says and why that client already looks like this.
// WithHTTPClient is a supported option, so the innermost cause is CALLER-CONTROLLED
// text: a transport can return any error it likes, with the signed URL in it, and the
// peel then hands that text straight through. These strings are copied into
// PromotedTweetWarning and persisted into a campaign's Steps, so "we cannot vouch for
// this text" has to mean it is not rendered at all.
//
// The named cases are the ones worth keeping diagnosable, and each emits OUR OWN fixed
// string rather than the error's: a custom transport's timeout error is still
// caller-controlled text even though the timeout classification is trustworthy. The real
// cause stays reachable through Unwrap() for errors.Is/As, which is where callers that
// need detail should be looking anyway.
func safeTransportCause(err error) string {
	if err == nil {
		return "transport failure"
	}
	switch {
	case errors.Is(err, context.Canceled):
		return "context canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "context deadline exceeded"
	}
	// errors.As reaches a net.Error through a *url.Error wrapper, so no peel is needed
	// to classify — only to render, which is the step this function no longer does.
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "timeout"
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return "connection closed"
	}
	switch {
	case errors.Is(err, syscall.ECONNREFUSED):
		return "connection refused"
	case errors.Is(err, syscall.ECONNRESET):
		return "connection reset by peer"
	case errors.Is(err, syscall.EHOSTUNREACH), errors.Is(err, syscall.ENETUNREACH):
		return "network unreachable"
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return "dns lookup failed"
	}
	// Default-deny. Any other cause — including every custom-transport error whose text
	// this package cannot vouch for — collapses to a generic, URL-free description.
	return "transport failure"
}

// isPreSendDialError reports whether a httpClient.Do error clearly happened
// BEFORE the request could be sent — a DNS resolution failure or a connect-time
// dial failure (connection refused / no route / network unreachable). Only these
// prove the request never reached X, so a mutation definitely did not happen.
// Mirrors the reddit/meta/googleads clients.
func isPreSendDialError(err error) bool {
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "dial" {
		if errors.Is(err, syscall.ECONNREFUSED) ||
			errors.Is(err, syscall.EHOSTUNREACH) ||
			errors.Is(err, syscall.ENETUNREACH) {
			return true
		}
	}
	return false
}

// ErrCreateTargetingIncomplete marks a CreateCampaign that stopped at the create-time targeting
// criteria (#564): the campaign and line item exist, but the line item's targeting was not
// applied, not confirmed or only partly applied, and nothing was authored or promoted. The partial
// result's Steps say which, in this client's own words; the marker lets the dispatcher classify
// the failure without reading the error's text, which can carry an upstream body.
var ErrCreateTargetingIncomplete = errors.New("twitter: the line item's create-time targeting is incomplete")

// createOutcomeAmbiguous reports whether a failed MUTATING request MAY have been
// applied by X despite the error — i.e. the request plausibly reached the server
// and its outcome is unknowable. Callers on the create path use it to decide
// whether a failed create is "may exist" (retain/reconcile) vs "not applied":
//   - transportError: the round-trip failed after a connection was established, or
//     a 2xx couldn't be read/decoded, so the mutation may have been received;
//   - *apiError with a 3xx status: redirect following is force-disabled (see
//     noFollow), so a 3xx is surfaced rather than followed; a 3xx on a mutating
//     request is not a definite rejection — X may have committed before redirecting;
//   - *apiError with a 5xx status: X received it and may have committed the
//     mutation before erroring.
//
// A definite 4xx (X rejected it), or any pre-send failure (validation, request
// build, a pre-connect dial error), means NOT applied → returns false.
//
// A transportError is always ambiguous; an *apiError is ambiguous on a 5xx
// regardless of method, on a 3xx ONLY for a mutating method (a GET redirect is not
// a create, so it stays non-ambiguous), and on a 429 ONLY for a mutating method (an
// exhausted mutating throttle may have committed). The 5xx + mutating-3xx handling
// mirrors the meta/reddit clients, but the mutating-429 branch matches LINKEDIN —
// reddit/meta treat an exhausted mutating 429 as a definite failure and have no such
// case (worth revisiting whether they should adopt this safer classification).
func createOutcomeAmbiguous(err error) bool {
	var te *transportError
	if errors.As(err, &te) {
		return true
	}
	var ae *apiError
	if !errors.As(err, &ae) {
		return false
	}
	// A 5xx may follow a committed create.
	if ae.StatusCode >= 500 {
		return true
	}
	// A 429 that SURVIVED the retry/backoff loop on a MUTATING request is ambiguous:
	// the throttle can be reported at or after the write is accepted, and doRequest
	// gives up only once retries are exhausted, so the create MAY already have
	// committed. Treat it as UNCONFIRMED (verify-before-retry), not a definite 4xx
	// rejection — a blind retry of a non-idempotent create (e.g. promoted_tweets)
	// could duplicate it. A 429 on a GET is not a create, so it stays non-ambiguous.
	if ae.StatusCode == http.StatusTooManyRequests && isMutatingMethod(ae.Method) {
		return true
	}
	// A 3xx on a MUTATING request reached a responder and may have committed a
	// resource before redirecting — UNCONFIRMED. A 3xx on a GET is not a create, so
	// it stays non-ambiguous. Gating on the method keeps this helper's contract
	// correct for any caller (not just the create path) and makes it genuinely
	// identical to the reddit/meta clients.
	return ae.StatusCode >= 300 && ae.StatusCode < 400 && isMutatingMethod(ae.Method)
}

// isMutatingMethod reports whether an HTTP method can create/modify server state,
// so a 3xx on it may hide a committed mutation. Mirrors the reddit/meta clients.
func isMutatingMethod(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	default:
		return false
	}
}

// maxListPages caps how many pages a name-lookup will page through, a safety
// bound against an unexpectedly huge account. The find-by-name callers request
// count=1000 (the X Ads v12 list max page size), so 25 pages cover up to
// 25 × 1000 = 25,000 records — comfortably beyond the ~8,000 active campaigns
// an X account can hold. Hitting the cap with a cursor still outstanding is
// treated as inconclusive (an error), never as "not found".
const maxListPages = 25

// listPageSize is the `count` both name lookups request, and X Ads v12's maximum list page
// size. It is a named constant because findByName compares the returned element count
// against it: X documents a page shorter than `count` as the last one, which is what lets a
// short page terminate the walk without a cursor while a FULL page without one is treated as
// inconclusive. A literal in the query strings and a second literal in that comparison could
// drift apart silently, and the walk would then either error on every page or trust a
// truncated one.
const listPageSize = 1000

func (c *Client) accountURL() string {
	return fmt.Sprintf("%s/%s/accounts/%s", c.baseURL, c.apiVersion, c.account.AccountID)
}

// statsURL is the X Ads synchronous analytics endpoint. Unlike every other
// endpoint this client calls, stats is NOT nested under /accounts/{id} — the
// account id is a trailing path segment instead: {base}/{version}/stats/accounts/{id}.
func (c *Client) statsURL() string {
	return fmt.Sprintf("%s/%s/stats/accounts/%s", c.baseURL, c.apiVersion, c.account.AccountID)
}

// request performs an account-scoped X Ads API GET/list request with OAuth1
// signing and 429 exponential-backoff retry. Any parameters must be encoded
// into path as a query string. Mirrors twitterRequest in the TS for reads.
func (c *Client) request(ctx context.Context, method, path string) (*apiResponse, error) {
	// Reads are idempotent by construction: this helper is GET/list only, so a 429
	// costs nothing to re-issue.
	return c.doRequest(ctx, method, path, nil, true /* idempotent */)
}

// createRequest performs an X Ads API create (POST) call. Per the X Ads v12
// contract, create endpoints (campaigns, line_items, promoted_tweets) accept
// their parameters as URL query parameters, not a JSON body. The params are
// appended to the request URL and also folded into the OAuth signature base
// string (OAuth 1.0a signs query params), and the request is sent with no
// body. Callers own the 1-req/sec write delay.
//
// idempotent is passed through to doRequest's 429 handling and is a PER-ENDPOINT
// property, not a property of POST: see doRequestAbs. Every caller states it
// explicitly rather than inheriting a default.
//
// As it stands, EVERY create passes false — campaigns, line_items, promoted_tweets and
// tweet alike — so the parameter currently distinguishes this helper from `request`
// above rather than one create from another. It is still a parameter, and still stated
// at each call site, because the REASONS differ and only one of them is permanent:
// campaigns and line_items are found-or-created by name, but that lookup runs above
// this retry loop and a retry from inside it re-POSTs regardless; promoted_tweets is
// refused on a repeat, but with DUPLICATE_PROMOTABLE_ENTITY, which does not name the
// holder, so the refusal is not proof of success. Tweet authoring is the one whose
// accidental repeat is irreversible — X publishes a SECOND tweet — and the one whose
// false can never be relaxed. Moving any of the others is an argument about that
// endpoint, which is what the per-call-site comments are for.
func (c *Client) createRequest(ctx context.Context, path string, params map[string]string, idempotent bool) (*apiResponse, error) {
	return c.doRequest(ctx, http.MethodPost, path, params, idempotent)
}

// doRequest is the shared HTTP path with OAuth1 signing and 429
// exponential-backoff retry. queryParams, when non-nil, are appended to the
// request URL (create calls pass their params here); the request carries no
// body in either mode. path is joined under the account-scoped root
// (accountURL) — callers whose endpoint is NOT nested under
// /accounts/{accountID} (e.g. the stats endpoint, which is
// /stats/accounts/{accountID}) must use doRequestAbs directly instead.
func (c *Client) doRequest(ctx context.Context, method, path string, queryParams map[string]string, idempotent bool) (*apiResponse, error) {
	// An empty path targets the account root itself (accountURL) — used by
	// verifyAccount's GET — so don't append a bare "/" that would change the URL.
	reqURL := c.accountURL()
	if p := strings.TrimPrefix(path, "/"); p != "" {
		reqURL += "/" + p
	}

	return c.doRequestAbs(ctx, method, reqURL, path, queryParams, idempotent)
}

// requestPage performs one page of an account-scoped paginated GET. The cursor rides
// on the WIRE URL only; the path recorded in any resulting error stays the caller's
// query-free collection path.
//
// That split is the whole reason this exists. A page cursor is an opaque token decoded
// straight out of an upstream response body, and doRequestAbs records its logPath into
// every apiError, transportError and preSendError it builds — errors that, on the
// authoring path, are rendered into PromotedTweetWarning and a persisted steps entry.
// Folding the cursor into the path handed to doRequest therefore published upstream
// response text into the campaign record, which is exactly what
// platform-error-must-not-carry-untrusted-or-credential-text forbids. ListAdAccounts
// already passed "the bare collection path, never reqURL" for this reason; the two
// account-scoped walks simply had no shared way to do the same thing until now.
func (c *Client) requestPage(ctx context.Context, path, cursor string) (*apiResponse, error) {
	reqURL := c.accountURL()
	if p := strings.TrimPrefix(path, "/"); p != "" {
		reqURL += "/" + p
	}
	if cursor != "" {
		// Escaped, but NOT trimmed: a cursor is an opaque server token and the exact
		// bytes X sent are the ones that have to go back.
		sep := "?"
		if strings.Contains(reqURL, "?") {
			sep = "&"
		}
		reqURL += sep + "cursor=" + url.QueryEscape(cursor)
	}
	// Reads are idempotent by construction, as in request: a 429 costs nothing to
	// re-issue because a GET commits nothing.
	return c.doRequestAbs(ctx, http.MethodGet, reqURL, path, nil, true /* idempotent */)
}

// drainAndClose discards a bounded amount of an unread response body before closing
// it. net/http only returns a connection to the idle pool when its body has been read
// to EOF and closed; closing an unread body makes the transport tear the connection
// down instead. On the 429 retry path that is exactly the wrong moment to do it —
// every rate-limited response would cost a fresh TCP+TLS handshake for the retry that
// follows. The limit matches readAll's: a body larger than maxResponseBody is not
// worth draining, so that connection is allowed to close.
func drainAndClose(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseBody))
	_ = resp.Body.Close()
}

// doRequestAbs is the shared HTTP path with OAuth1 signing and 429
// exponential-backoff retry, targeting reqURL directly (no accountURL()
// prefixing). logPath is used only for error labeling (apiError/transportError
// Path field), so callers whose reqURL isn't accountURL()-rooted can still
// pass a meaningful label. queryParams, when non-nil, are appended to reqURL.
//
// idempotent gates the 429 retry, and is an EXPLICIT PARAMETER rather than something
// inferred from the HTTP method — the same discipline the googleads client states for
// its own doRequest, where POST `:search` is read-only and POST `:mutate` must not be
// retried. Here the split does not follow the method either.
//
// The question it asks is narrow and easy to get wrong: is a repeat of THIS request,
// issued from inside this loop, safe? Only server-side convergence answers yes. NOTHING
// on the create path qualifies, promoted_tweets included — an earlier revision passed
// true for it on the reasoning that X refuses the repeat with DUPLICATE_PROMOTABLE_ENTITY,
// which is true and is not convergence. X returns that same code when the tweet is
// promoted by a DIFFERENT line item, so the refusal does not say the association this
// call wanted exists; the caller (deliberately) does not treat it as success, and turns
// it into a manual-verification warning instead. Retrying therefore converts a transient
// throttle into a permanent "verify this by hand" on an association that may well have
// been made correctly the first time. It passes false. The campaign and line-item creates
// do NOT, and an earlier revision passed true for them by conflating two different
// things: those paths ARE found-or-created by name, but the lookup that makes that
// true runs in the caller, ABOVE this function. A retry from inside this loop re-POSTs
// without repeating it, so if X committed the write and then reported a 429, the
// retry creates a duplicate campaign or line item — the precise outcome the by-name
// lookup exists to prevent. They pass false. Tweet authoring passes false for the
// plainer reason that it has no lookup and no idempotency key at all: X publishes a
// SECOND tweet.
//
// A 429 stays an *apiError either way, so createOutcomeAmbiguous still classifies the
// mutating case as UNCONFIRMED and the caller still tells the operator to verify in X
// Ads Manager before retrying. What false removes is this layer silently doing the
// unverified retry on the operator's behalf; what it costs is that a throttled create
// now surfaces for reconciliation instead of riding out the rate limit, which is the
// correct trade when the alternative is a duplicate nobody was told about.
func (c *Client) doRequestAbs(ctx context.Context, method, reqURL, logPath string, queryParams map[string]string, idempotent bool) (*apiResponse, error) {
	return c.doRequestAbsCounted(ctx, method, reqURL, logPath, queryParams, idempotent, nil)
}

// doRequestAbsCounted is doRequestAbs with one addition: when retried is non-nil it is
// incremented once for every 429 this loop answered by RETRYING (sleeping and re-issuing).
//
// It exists for the one caller that must know: a mutate whose final attempt failed DEFINITELY
// after an earlier attempt was throttled. A 429 does not say the write was refused — the
// throttle can be reported at or after the write is accepted — so a later 400 answers only the
// LAST attempt and cannot confirm the earlier one changed nothing. UpdateCampaignBudget uses the
// count to report such an outcome as UNCONFIRMED (retriedUnconfirmedError) rather than as a
// definite refusal. The counter is caller-owned, never a field on the shared Client, because
// the client is shared by every concurrent caller for the account (see Client).
func (c *Client) doRequestAbsCounted(ctx context.Context, method, reqURL, logPath string, queryParams map[string]string, idempotent bool, retried *int) (*apiResponse, error) {
	// Entry-time only — see errRequestContextAlreadyDone. Without it a caller that had
	// already cancelled got the context error back out of http.Client.Do wrapped as a
	// transportError, which ProbeNotSent does not recognise: the probe then charged X's
	// upstream-call series with an error sample for a request X never received.
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("%w: %w", errRequestContextAlreadyDone, err)
	}

	path := logPath

	if len(queryParams) > 0 {
		vals := url.Values{}
		for k, v := range queryParams {
			vals.Set(k, v)
		}
		sep := "?"
		if strings.Contains(reqURL, "?") {
			sep = "&"
		}
		reqURL += sep + vals.Encode()
	}

	for attempt := 0; attempt <= retryMax; attempt++ {
		authHeader, err := c.buildOAuthHeader(method, reqURL, nil)
		if err != nil {
			return nil, &requestNotSentError{Method: method, Path: path, stage: "sign request", err: err}
		}

		req, err := http.NewRequestWithContext(ctx, method, reqURL, http.NoBody)
		if err != nil {
			return nil, &requestNotSentError{Method: method, Path: path, stage: "build request", err: err}
		}
		req.Header.Set("Authorization", authHeader)

		resp, err := c.httpClient.Do(req)
		if err != nil {
			// A Do error that clearly happened BEFORE the request could be sent (DNS
			// failure, connection refused, no route) means NOT sent — return it plain
			// so a create is treated as "not applied". A failure after a connection was
			// established (mid-flight timeout, EOF) is ambiguous → transportError so a
			// create is treated as "may exist". Mirrors the sibling clients.
			if isPreSendDialError(err) {
				// Wrap in preSendError (not a raw %w of err): err is typically a
				// *url.Error whose render embeds the request URL, which would leak into
				// persisted Steps. preSendError.Error() strips the URL but Unwrap()
				// retains the cause for errors.Is/As.
				return nil, &preSendError{Method: method, Path: path, err: err}
			}
			return nil, &transportError{Method: method, Path: path, err: err}
		}

		if resp.StatusCode == http.StatusTooManyRequests {
			// If this was the last attempt, don't sleep+retry: the loop would
			// exit and the 429 would otherwise fall through to the generic
			// non-2xx return below. Surface the intended exhausted-rate-limit
			// error instead. A NON-idempotent call takes the same exit on its
			// FIRST 429: X may already have committed the write it throttled,
			// and re-issuing it would publish a duplicate.
			if attempt >= retryMax || !idempotent {
				drainAndClose(resp)
				return nil, &apiError{StatusCode: http.StatusTooManyRequests, Method: method, Path: path}
			}
			waitDur := c.parseRetryAfter(resp)
			drainAndClose(resp)
			if waitDur > 0 {
				// The server declared a reset time (Retry-After delay or
				// X-Rate-Limit-Reset epoch). Honor it rather than clamping to a
				// small value and burning every retry while still limited. If the
				// wait exceeds our cap, sleeping would consume a retry without any
				// chance of the window clearing, so abort with the rate-limit error.
				if waitDur > maxRetryWait {
					return nil, &apiError{StatusCode: http.StatusTooManyRequests, Method: method, Path: path}
				}
			} else {
				// No server-declared reset: fall back to computed exponential
				// backoff, clamped to maxRetryWait to match the header path above.
				// (Bounded in practice today since attempt <= retryMax, but clamp
				// defensively so the two 429 paths stay consistent.)
				waitDur = writeDelay * time.Duration(1<<uint(attempt))
				if waitDur > maxRetryWait {
					waitDur = maxRetryWait
				}
			}
			if err := sleepCtx(ctx, waitDur); err != nil {
				// The 429 already happened; we are only waiting to RETRY it. Returning the
				// bare ctx.Err() here would erase that, and a mutating 429 is ambiguous —
				// the throttle can be reported at or after the write is accepted. This is
				// reachable in production: maxRetryWait (90s) exceeds the orchestrator's
				// toggleCallTimeout (45s), so a server-declared Retry-After in between is
				// accepted for sleeping and then interrupted by the deadline. Surfacing
				// "not modified" there would tell an operator nothing changed after a
				// pause that may well have applied. Preserve the 429 so
				// createOutcomeAmbiguous/IsOutcomeUnconfirmed still classify it, and keep
				// the cancellation cause attached for callers that inspect it.
				return nil, &apiError{
					StatusCode: http.StatusTooManyRequests,
					Method:     method,
					Path:       path,
					err:        err,
				}
			}
			// Re-reserve a pacing slot before re-issuing a WRITE. The backoff above waits
			// out the 429, but it is not a pacing reservation: while this caller sleeps,
			// another writer on the same client can reserve the instant this retry is
			// about to fire at, so the retry and that writer would issue together and
			// rebuild the very burst the pacer exists to prevent. Reads are excluded --
			// they never consume the write budget.
			if isWriteMethod(method) {
				if perr := c.pace(ctx); perr != nil {
					// Same reasoning as the sleepCtx arm above: the 429 already happened
					// and a mutating 429 is ambiguous, so preserve it rather than
					// returning a bare ctx error that would read as "nothing changed".
					return nil, &apiError{
						StatusCode: http.StatusTooManyRequests,
						Method:     method,
						Path:       path,
						err:        perr,
					}
				}
			}
			if retried != nil {
				*retried++
			}
			continue
		}

		respBody, readErr := readAll(resp)
		_ = resp.Body.Close()

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			// Return a TYPED apiError carrying status/method/path and X's MACHINE-
			// READABLE error codes (e.g. DUPLICATE_PROMOTABLE_ENTITY) — but NOT the raw
			// response body, which can reflect signed URLs / destination secrets and
			// may be persisted into Steps. Callers classify on the code, not the body.
			// A read error just means no codes are available. createOutcomeAmbiguous
			// uses the type to treat a mutating 3xx/5xx as "may exist" while a definite
			// 4xx is a clean failure.
			return nil, &apiError{StatusCode: resp.StatusCode, Method: method, Path: path, ErrorCodes: parseErrorCodes(respBody), errorParams: parseErrorParams(respBody)}
		}
		if readErr != nil {
			// A 2xx with a body we couldn't fully/cleanly read is AMBIGUOUS on a
			// mutating call: X may have committed but we can't read the result. Wrap
			// as transportError so a create is treated as "may exist".
			return nil, &transportError{Method: method, Path: path, err: fmt.Errorf("read response body: %w", readErr)}
		}

		var out apiResponse
		if len(respBody) > 0 {
			if err := json.Unmarshal(respBody, &out); err != nil {
				// A 2xx we can't decode is AMBIGUOUS on a mutating call: X returned
				// success but we can't read the payload (id). Wrap as transportError so a
				// create is treated as "may exist" rather than a definite failure.
				return nil, &transportError{Method: method, Path: path, err: fmt.Errorf("decode response: %w", err)}
			}
		}
		out.raw = respBody
		return &out, nil
	}

	return nil, &apiError{StatusCode: http.StatusTooManyRequests, Method: method, Path: path}
}

// parseRetryAfter returns how long to wait before retrying a 429, or 0 if no
// usable header is present. Header precedence mirrors the official X Ads SDK:
// X-Account-Rate-Limit-Reset (account-scoped limits) is checked first, then
// X-Rate-Limit-Reset (endpoint-scoped), then Retry-After. Both *-Rate-Limit-Reset
// headers carry a Unix epoch timestamp (the X Ads API commonly returns only these
// on a 429), so they must be converted to a duration-until-reset rather than
// treated as a delay. Retry-After is either a delay in seconds or an HTTP-date.
// Never returns a negative duration.
func (c *Client) parseRetryAfter(resp *http.Response) time.Duration {
	// Account-scoped rate limits take precedence: an account-scoped 429 stays
	// limited across every endpoint until this reset, so honoring the shorter
	// endpoint header (or falling back to exponential backoff) would burn retries
	// while still limited.
	if d := c.resetHeaderDelay(resp.Header.Get("X-Account-Rate-Limit-Reset")); d > 0 {
		return d
	}
	if d := c.resetHeaderDelay(resp.Header.Get("X-Rate-Limit-Reset")); d > 0 {
		return d
	}
	if v := strings.TrimSpace(resp.Header.Get("Retry-After")); v != "" {
		// Delay-seconds form. ParseInt (not Atoi) into an int64 so a large numeric
		// value is captured rather than overflowing the platform int that Atoi
		// returns (which on a 32-bit int would surface as an error and silently
		// drop a real, if outsized, reset). Mirrors reddit's parseRetryAfter.
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
			// Even a validly-parsed int64 seconds value can overflow when scaled to
			// nanoseconds: time.Duration(n)*time.Second wraps NEGATIVE for n beyond
			// ~9.2e9, which would slip past the caller's `> maxRetryWait` abort and
			// trigger an immediate retry before the declared reset. Guard the
			// conversion: any n STRICTLY ABOVE the max-wait ceiling (in seconds)
			// already exceeds the cap, so report a duration just over maxRetryWait
			// and let the caller's over-cap abort fire — never perform the wrapping
			// multiply. A value EXACTLY at the cap is allowed through and returned
			// as-is (via the multiply below), so it isn't spuriously aborted.
			if n > int64(maxRetryWait/time.Second) {
				return maxRetryWait + time.Second
			}
			return time.Duration(n) * time.Second
		}
		if t, err := http.ParseTime(v); err == nil {
			if d := t.Sub(c.timeFn()); d > 0 {
				return d
			}
		}
	}
	return 0
}

// resetHeaderDelay interprets a *-Rate-Limit-Reset header value (a Unix epoch
// timestamp) as a duration-until-reset relative to the injectable clock. Returns
// 0 for an empty/unparseable value or a reset that has already passed.
func (c *Client) resetHeaderDelay(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	epoch, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return 0
	}
	if d := time.Unix(epoch, 0).Sub(c.timeFn()); d > 0 {
		return d
	}
	return 0
}

// pace reserves the next write slot on this client's pacer, blocking until at least
// writeDelay has elapsed since the previously reserved write, and honoring
// context cancellation. A non-positive writeDelay disables pacing entirely
// (used by tests).
//
// The bound is on the PACER, not on the call site, and the pacer is the AD
// ACCOUNT's when the client was built WithAccountPacers (the dispatcher always
// does): every write issued through ANY client for that account in this process --
// whichever project's connection built it, from any goroutine -- passes through the
// same pacer.mu, so N concurrent callers are spaced writeDelay apart in aggregate
// rather than each sleeping in parallel and then firing together. That is what keeps
// concurrent dispatches for one account within X's documented 1 write/sec. A client
// built without a registry paces privately.
//
// pacer.mu is held ACROSS the wait, which serializes writers. That is intentional
// and not merely an implementation shortcut: releasing the lock while waiting
// would let every queued caller read the same pacer.next, wait to the same
// instant, and issue simultaneously -- the exact failure being fixed. Waiting
// under the lock makes each caller reserve a distinct slot. Only WRITES take this
// path; reads (request/doRequest via the GET/list helpers) never call pace and
// remain fully concurrent, since they do not spend the write budget. Read endpoints
// have their own X-side limit windows; those are handled by the 429 backoff, not by
// serialising reads behind the write pacer.
//
// A sync.Mutex, not a channel semaphore selecting on ctx.Done(). The semaphore
// would make the QUEUEING WAIT itself cancellable, which this does not: a caller
// whose context dies while queued still waits for the lock before returning. That
// was considered and rejected for now because the cancellable-wait version has to
// hand the reservation to the next waiter correctly on every abandonment path, and
// getting that wrong reintroduces the burst this exists to prevent -- a worse
// failure than a late return. What the ctx check below buys instead is that a
// cancellation OBSERVED BEFORE ADMISSION reserves no slot and issues no write, so
// such a caller cannot push a live writer back. Not the stronger "a dead caller
// never reserves": cancellation can still land between that final check and the
// pacer.next update, and TestPaceCancelAtWaitExpiryReservesNothing documents and
// tolerates that residual window -- measured near 0.5%, against roughly 98% before
// the check existed. The cost is bounded by the writes already queued ahead of it,
// each one writeDelay long. If that queueing latency ever becomes the binding constraint,
// the semaphore is the upgrade, and it belongs with the account-scoped limiter in
// LFXV2-2665 rather than bolted onto a per-instance pacer.
//
// SCOPE -- the AD ACCOUNT within this PROCESS, when the client was built
// WithAccountPacers (pacer.go; the dispatcher always does). Two PROJECTS whose
// connections point at the same ad account, and a cache replacement built while an
// in-flight caller still holds its predecessor, all pace against the one pacer for
// that account, whose lifetime is independent of the client cache. A client built
// without a registry paces privately (tests, and nothing else).
//
// Separate REPLICAS still pace independently, stats-job creation included: any pod may
// create stats jobs, and the number OUTSTANDING on an account is bounded across replicas by
// the shared ledger (domain.XStatsJobLedger), not by this pacer. For ordinary writes the
// residue is left to the 429 exponential-backoff retry in doRequestAbs, which remains the
// backstop. A stats-job POST is not retried on a 429 (a throttled create may have
// committed): the read fails, the create is charged to the ledger as an unknown job, and
// the user retries. Cross-replica coordination is tracked by LFXV2-2665
// (durable dispatch).
//
// LIMIT -- this spaces ADMISSIONS, not sends. pacer.mu is released when pace returns,
// before httpClient.Do runs, so a caller delayed in transport setup (DNS, TCP, TLS)
// can have its request reach X later than its slot, and a subsequent caller admitted
// writeDelay afterwards that connects instantly can overtake it. Admissions are
// therefore >= writeDelay apart while SENDS are only approximately so.
//
// Closing that gap means holding the pacer across the HTTP round trip, which is a
// different and more invasive design: it would serialise every write behind the
// slowest in-flight request, so one stalled connection would block the account's
// writes for up to the 30s request timeout rather than for writeDelay. That trade is
// deliberately NOT taken here -- it is a change to how dispatch behaves under a slow
// upstream, not a pacing detail -- and the residual overtake is bounded by transport
// jitter and backstopped by the 429 retry. It belongs with the account-scoped limiter
// in LFXV2-2665, which has to solve the same problem across replicas anyway.
//
// The injected clock (c.timeFn) governs the RESERVATION arithmetic only -- the
// instants compared and stored in pacer.next. The wait itself is a real
// time.NewTimer inside sleepCtx, so a test cannot skip wall-clock time by advancing
// timeFn; what it gets is deterministic reservation SPACING, not a virtual sleep.
func (c *Client) pace(ctx context.Context) error {
	if c.writeDelay <= 0 {
		return nil
	}

	c.pacer.mu.Lock()
	defer c.pacer.mu.Unlock()

	// Check cancellation BEFORE reserving anything, and check it HERE rather than before the
	// Lock so it also covers time spent queued: sync.Mutex.Lock is not context-aware, so a
	// caller can sit behind several writeDelay-long holders and have its deadline pass while
	// waiting. One check after acquiring therefore subsumes the pre-lock case.
	//
	// It is needed because the wait arm below is not reached on every path. When the pacer is
	// IDLE there is nothing to wait for, so an already-dead caller would take the no-wait path,
	// never touch ctx, and still burn a slot — pushing the next real writer back by writeDelay
	// for a write that was never issued.
	//
	// This does NOT make waiting for the lock itself cancellable; it bounds the damage to one
	// slot-hold rather than letting a dead caller consume a reservation.
	if err := ctx.Err(); err != nil {
		return err
	}

	now := c.timeFn()
	// The zero value means no write has been issued yet: the first write on a fresh
	// client goes immediately rather than paying a delay for a slot nobody used.
	if !c.pacer.next.IsZero() {
		if wait := c.pacer.next.Sub(now); wait > 0 {
			if c.onPaceWait != nil {
				c.onPaceWait(ctx, wait)
			}
			if err := sleepCtx(ctx, wait); err != nil {
				// Cancelled while waiting: no write is issued, so do NOT advance the
				// reservation. Advancing here would make a cancelled caller push the
				// next real writer back by a slot it never used.
				return err
			}
			// Re-check AFTER the wait. sleepCtx selects between the timer and ctx.Done(),
			// and Go picks uniformly at random when both are ready — so a caller whose
			// deadline expires at the same instant its wait ends can be handed the timer
			// arm and return nil. Without this it would then reserve a slot for a write
			// its dead context can no longer issue, breaking the no-slot-on-cancellation
			// invariant on a tie. Measured before the fix: 300/300 tied callers reserved.
			if err := ctx.Err(); err != nil {
				return err
			}
			now = c.timeFn()
		}
	}
	// Reserve this caller's slot from the later of "now" and the previous
	// reservation, so a burst that arrives while the pacer is idle cannot collapse
	// into the same instant.
	admitted := now
	if c.pacer.next.After(now) {
		admitted = c.pacer.next
		c.pacer.next = c.pacer.next.Add(c.writeDelay)
	} else {
		c.pacer.next = now.Add(c.writeDelay)
	}
	// onAdmit reports this caller's context and the instant it was CLEARED to write,
	// while pacer.mu is still held. Tests use it because sampling after pace returns can
	// establish neither order (a goroutine preempted between the return and its own
	// read can record after a later caller) nor liveness (a context can die in that
	// same gap). nil in production.
	if c.onAdmit != nil {
		c.onAdmit(ctx, admitted)
	}
	return nil
}

// isWriteMethod reports whether an HTTP method mutates, and therefore whether a
// request through doRequestAbs spends from X's 1 write/sec account budget. GET is
// the only method this client uses for reads (accounts.go, metrics.go).
func isWriteMethod(method string) bool {
	return method != http.MethodGet && method != http.MethodHead
}

// nextWriteAt returns the currently reserved next-write instant under pacer.mu.
// Test-facing: reading c.pacer.next directly would touch mutex-guarded state
// without the mutex, which is the pattern this accessor exists to avoid.
func (c *Client) nextWriteAt() time.Time {
	c.pacer.mu.Lock()
	defer c.pacer.mu.Unlock()
	return c.pacer.next
}

// sleepCtx waits for d, honoring context cancellation.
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

// readAll reads up to maxResponseBody bytes (plus one, so truncation is
// detectable) from the response, surfacing both read and truncation errors
// rather than silently discarding them. io.ReadAll can return bytes together
// with an error, so a discarded error can hide a partial/corrupt body and turn
// a transport failure into a misleading JSON decode error downstream.
func readAll(resp *http.Response) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBody+1))
	if err != nil {
		return body, fmt.Errorf("read response body: %w", err)
	}
	if int64(len(body)) > maxResponseBody {
		return body[:maxResponseBody], fmt.Errorf("response body exceeds %d bytes", maxResponseBody)
	}
	return body, nil
}

// ---------------------------------------------------------------------------
// Conversion + formatting helpers
// ---------------------------------------------------------------------------

// toMicroCurrency converts USD to micro-currency (x 1,000,000), rounded.
func toMicroCurrency(usd float64) int64 {
	return int64(math.Round(usd * 1_000_000))
}

// fromMicroCurrency converts micro-currency back to USD (/ 1,000,000).
func fromMicroCurrency(micro int64) float64 {
	return float64(micro) / 1_000_000
}

// toIso8601Utc formats a YYYY-MM-DD date string as an ISO8601 UTC timestamp
// at midnight. Mirrors toIso8601Utc in the TS.
func toIso8601Utc(dateStr string) string {
	return dateStr + "T00:00:00Z"
}

// ---------------------------------------------------------------------------
// Campaign lookup (idempotency)
// ---------------------------------------------------------------------------

type campaignElement struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Deleted, CampaignID and FundingInstrumentID are read only for the reuse checks in
	// findByNameChecked: a deleted element is never reused, and the provenance fields are
	// compared when X reports them (a line item's parent campaign, a campaign's funding
	// instrument) so a lookup whose server-side filter was not honoured cannot hand back an
	// element from somewhere else.
	Deleted             bool   `json:"deleted"`
	CampaignID          string `json:"campaign_id"`
	FundingInstrumentID string `json:"funding_instrument_id"`
}

// findCampaignByName returns the id of a campaign matching name, or "" if no
// such campaign exists. A non-nil error signals a transient/unexpected lookup
// failure (failed GET or undecodable response) — the caller must abort rather
// than treat it as "not found" and create a duplicate.
func (c *Client) findCampaignByName(ctx context.Context, name string) (string, error) {
	// q=<name> is X Ads' server-side name filter: it narrows the list to entities
	// whose name matches, so a lookup is O(matches) instead of scanning the whole
	// account (which could exceed the page cap on a large account and fail
	// name-based idempotency). q does substring/prefix matching, so findByName
	// still enforces the EXACT-name comparison locally. count=1000 (max page size,
	// independent of cursor) keeps any residual paging cheap.
	//
	// PROVENANCE. The path is account-scoped, so X resolves the name inside the
	// connection's account. A same-named campaign that reports a DIFFERENT funding
	// instrument is refused rather than reused: it bills somewhere this connection is not
	// configured to bill, so adopting it would spend through the wrong instrument, and
	// creating beside it would leave two campaigns under one name.
	//
	// The q value is nameSearchQuery(name), not name itself: a later-slot name carries a
	// "#n" token (and an event or project name may carry a '#'), and how X's search treats
	// '#' is unverified. A prefix is a superset under prefix or substring matching alike, and
	// the exact comparison stays local.
	fi := c.account.FundingInstrumentID
	path := "campaigns?with_deleted=false&count=" + strconv.Itoa(listPageSize)
	if q := nameSearchQuery(name); q != "" {
		path += "&q=" + url.QueryEscape(q)
	}
	return c.findByNameChecked(ctx, path, name, func(it campaignElement) error {
		if got := strings.TrimSpace(it.FundingInstrumentID); got != "" && fi != "" && got != fi {
			return fmt.Errorf("lookup %q: a same-named campaign is on a different funding instrument than this connection's, so it is not reused and no duplicate is created; rename or remove it in X Ads Manager", name)
		}
		return nil
	})
}

// nameSearchQuery returns the q filter for a campaign or line-item name lookup: the name up to
// its first '#', with trailing spaces trimmed. A name without '#' is returned unchanged, so its
// query is byte-identical to before. A '#' comes from a later slot's token ("... Prospecting #2
// | ...") or from the event or project name ("C# Dev Summit"), and X's search has not been
// verified to match it; the shorter prefix still matches the full name under prefix or
// substring search, and findByNameChecked compares names exactly. "" means no usable prefix:
// the caller drops q and walks the whole list, which the page cap still bounds and fails
// closed on.
func nameSearchQuery(name string) string {
	if i := strings.IndexByte(name, '#'); i >= 0 {
		name = name[:i]
	}
	return strings.TrimRight(name, " ")
}

// findLineItemByName returns the id of a line item matching name within a
// campaign, or "" if none exists. A non-nil error signals a lookup failure the
// caller must not swallow (see findCampaignByName).
func (c *Client) findLineItemByName(ctx context.Context, campaignID, name string) (string, error) {
	// The X Ads list endpoint filters line items with campaign_ids (plural);
	// campaign_id (singular) is the CREATE parameter. Using the singular key here
	// would leave the lookup unscoped and could reuse a same-named line item from
	// another campaign.
	// q=<name> is the server-side name filter (see findCampaignByName); it makes
	// the lookup O(matches), not O(account), while findByName still enforces the
	// exact-name match locally. count=1000 is the max page size.
	//
	// PROVENANCE. A match that reports a parent campaign other than campaignID means the
	// campaign_ids filter was not honoured, so nothing in the page is known to belong to
	// this campaign: refused, never reused.
	//
	// q is nameSearchQuery(name) for the same reason as the campaign lookup: a '#' in the
	// event name reaches the line-item name.
	path := "line_items?campaign_ids=" + url.QueryEscape(campaignID) + "&with_deleted=false&count=" + strconv.Itoa(listPageSize)
	if q := nameSearchQuery(name); q != "" {
		path += "&q=" + url.QueryEscape(q)
	}
	return c.findByNameChecked(ctx, path, name, func(it campaignElement) error {
		if got := strings.TrimSpace(it.CampaignID); got != "" && got != campaignID {
			return fmt.Errorf("lookup %q: a same-named line item reports a different parent campaign than the one looked up, so the lookup's campaign filter cannot be trusted; aborting to avoid reusing or duplicating the wrong line item", name)
		}
		return nil
	})
}

// findByName pages through a cursor-paginated X Ads list endpoint (campaigns /
// line_items) looking for an element whose name matches exactly. It returns
// (id, nil) on a match, ("", nil) for a genuine not-found (the pages were read
// successfully but held no match), and ("", err) when a page GET or decode
// fails — so a transient error is never conflated with "not found" and the
// caller can abort instead of creating a duplicate. A name match whose element
// carries no usable id is likewise returned as ("", err), not ("", nil), so the
// caller does not follow with a create and duplicate an existing element. It
// follows next_cursor so a match beyond the first page is still found, bounded
// by maxListPages.
func (c *Client) findByName(ctx context.Context, path, name string) (string, error) {
	return c.findByNameChecked(ctx, path, name, nil)
}

// findByNameChecked is findByName with two reuse rules on top, both of which fail closed:
//
//   - AMBIGUITY. X does not enforce name uniqueness, so a name can match more than one live
//     element. The walk reads every page and refuses when two or more elements carry the
//     exact name, rather than reusing whichever X happened to list first: the guess could
//     adopt a campaign another operator created, and creating a third would only add to the
//     pile. The operator resolves it in X Ads Manager.
//   - PROVENANCE. check, when non-nil, vets each exact-name match (parent campaign, funding
//     instrument); its error aborts the lookup. A match X reports as deleted is skipped.
//
// Both refusals are lookup errors, so the caller aborts before any create — exactly as it
// does for a lookup it cannot complete.
func (c *Client) findByNameChecked(ctx context.Context, path, name string, check func(campaignElement) error) (string, error) {
	matchID := ""
	cursor := ""
	for page := 0; page < maxListPages; page++ {
		// requestPage keeps the cursor on the wire URL and off the error path — see
		// its doc; a lookup failure here surfaces in the same persisted places the
		// authoring path's does.
		resp, err := c.requestPage(ctx, path, cursor)
		if err != nil {
			return "", fmt.Errorf("lookup %q: %w", name, err)
		}
		if resp == nil {
			return "", fmt.Errorf("lookup %q: empty response", name)
		}
		// The page's raw body must pass identityjson before it is decoded (PR #358 review):
		// encoding/json resolves a repeated key — exact or case-folded — last-wins, so a row
		// carrying `"deleted":false,"deleted":true` would read as deleted, be skipped, and turn
		// a live match into a not-found the caller answers with a duplicate create.
		if err := identityjson.Check(resp.raw); err != nil {
			return "", fmt.Errorf("lookup %q: a page that cannot be trusted, so the name cannot be confirmed absent; aborting to avoid creating a duplicate: %w", name, err)
		}
		// Declared INSIDE the loop so it starts nil on every iteration and its nil-ness
		// is decided by this page's body alone.
		var items []campaignElement
		// resp.Data is nil ONLY when the `data` key was absent entirely. An explicit
		// `"data":null` is NOT nil here — encoding/json stores the four bytes `null` in a
		// json.RawMessage — so neither a nil nor a length check separates absent from null
		// from a present `[]`. Both shapes are admitted to the decode and the check that
		// catches them is on `items` AFTER decoding: a present `[]` decodes to a non-nil
		// empty slice, while both absent and null leave it nil.
		if len(resp.Data) > 0 {
			if err := json.Unmarshal(resp.Data, &items); err != nil {
				return "", fmt.Errorf("lookup %q: decode list: %w", name, err)
			}
		}
		// A nil slice means the body carried no result set at all, which is NOT the same
		// claim as an empty one. `"data":null` decodes without error, so nothing upstream
		// of here objects, and the walk would otherwise fall through to the cursor
		// classification — where a null cursor reads as X's documented exhaustion and
		// yields ("", nil). That is a confident not-found derived from a body that never
		// reported a result set, and the caller answers it with a create POST.
		//
		// A present `[]` is a genuine, well-formed "no elements" answer and must keep
		// flowing through to the ordinary not-found path, or the first create on an empty
		// account would break. That is the distinction the post-decode nil check makes and
		// a length check cannot. ListAdAccounts guards identically; the two walks must not
		// diverge on what an absent result set means.
		if items == nil {
			return "", fmt.Errorf("lookup %q: 2xx response carried no data field, so the name cannot be confirmed absent; aborting to avoid creating a duplicate", name)
		}
		for _, it := range items {
			if it.Name != name || it.Deleted {
				continue
			}
			// A match with no usable id cannot be reused. Returning ("", nil)
			// here would read as "not found" and drive the caller into a create
			// POST, risking a duplicate of an element that already exists.
			// Surface it as a lookup error so the caller aborts instead.
			if it.ID == "" {
				return "", fmt.Errorf("lookup %q: matching element has no id; aborting to avoid creating a duplicate", name)
			}
			if check != nil {
				if err := check(it); err != nil {
					return "", err
				}
			}
			if matchID != "" && matchID != it.ID {
				return "", fmt.Errorf("lookup %q: more than one live element carries this exact name, so which one an earlier attempt created cannot be told; nothing is reused or created — remove or rename the extra one in X Ads Manager", name)
			}
			matchID = it.ID
		}
		// Terminating the walk as "not found" is a CLAIM the caller acts on with a create
		// POST, so it must not rest on a body that never said the results were exhausted.
		//
		// X's documented rule is what discriminates: "If less than count entities are
		// returned in the current page of the result set, the next_cursor value will be
		// null." A SHORT page is therefore conclusively the last one on its own evidence,
		// whatever the cursor field does — that is the ordinary terminating page and it
		// stays a clean not-found. A FULL page (exactly listPageSize) is the ambiguous
		// one: X owes a cursor there, so a body whose cursor is UNKNOWABLE — the key
		// absent, or present but an empty string, neither of which X's contract gives a
		// meaning — leaves it unknown whether another page holds the name. The page cap
		// below does not cover this, being reachable only while a usable cursor keeps
		// arriving.
		//
		// The three shapes are classified by cursorVerdict, shared with ListAdAccounts, so
		// the two walks cannot disagree about what a cursor means again.
		switch cursorVerdict(resp) {
		case cursorUnknowable:
			if len(items) >= listPageSize {
				return "", fmt.Errorf("lookup %q: a full page of %d returned no next_cursor X gives a meaning to (absent or empty, not the documented null), so the name cannot be confirmed absent; aborting to avoid creating a duplicate", name, listPageSize)
			}
			// Short page: conclusively the last one under X's documented rule, so the
			// cursor's shape does not matter and this is a genuine not-found (or the
			// single match the walk already holds).
			return matchID, nil
		case cursorExhausted:
			return matchID, nil
		case cursorMore:
			cursor = resp.NextCursor
		}
	}
	// Hit the page cap with a cursor still outstanding: we can't be sure the name
	// doesn't exist further on, so return an error rather than "not found" (which
	// would let the caller create a duplicate).
	return "", fmt.Errorf("lookup %q: exceeded %d pages with more results remaining; aborting to avoid creating a duplicate", name, maxListPages)
}

// ---------------------------------------------------------------------------
// Campaign name + UTM builders
// ---------------------------------------------------------------------------

// buildTwitterCampaignName composes the 8-segment campaign name the data pipeline parses
// positionally: Program | Event | Region | Objective | Targeting | Ad Format | Project | Funnel.
//
// An unlabelled slot-1 input (no StageToken, Tactic or SlotToken) composes the same name as
// before — Targeting "Prospecting", Funnel "MoFU". A labelled or later-slot input changes only
// the Targeting segment and the Funnel segment (the stage token); the label and slot never become
// a segment of their own, and never touch the Event (2) or Project (7) segments the pipeline
// joins on.
//
// Since #587 the Targeting segment is "Retargeting" for a retargeting campaign
// (targetingSegment): lf-dbt reads an 8-segment name by position and stores the segment as-is, so
// "Prospecting retargeting" was stored as the targeting value.
//
// Since #728 the Region segment is the region of the first GeoTargets country the shared table
// lists (nameregion.OfCodes), as on Meta and Reddit; Global when no country is targeted or none is
// listed. Before, it was always Global.
//
// Since #731 the Event segment carries the edition year when the event name names none
// (nameedition.EventName, EditionYear), and the Objective segment follows the line item's goal
// (twitterNameObjective: Traffic, or Conversions for WEBSITE_CONVERSIONS) instead of a fixed
// Awareness. No segment moves.
//
// The name is also the key CreateCampaign reuses a campaign by, so a campaign created under an
// earlier shape is still found on a retry: CreateCampaign falls back to the names
// twitterCampaignNameFallbacks lists.
func buildTwitterCampaignName(in CampaignInput) string {
	name := composeTwitterCampaignName(in, in.EditionYear, nameregion.OfCodes(in.GeoTargets), twitterNameObjective(in.Goal), targetingSegment(in.Tactic, in.SlotToken))
	// The year and the objective word make a name up to 7 runes longer than before #731. A name
	// that only they would push past X's limit keeps the shape it had before, which passed, so no
	// create that went through before is now refused.
	if len([]rune(name)) > maxEntityNameLen {
		if earlier := preEditionTwitterCampaignName(in); len([]rune(earlier)) <= maxEntityNameLen {
			return earlier
		}
	}
	return name
}

// Objective segment words (#731), the vocabulary LinkedIn, Meta and Reddit names already use.
const (
	nameObjectiveTraffic     = "Traffic"
	nameObjectiveConversions = "Conversions"
	// nameObjectiveAwareness is the word every X name carried before #731, whatever the goal.
	nameObjectiveAwareness = "Awareness"
)

// twitterNameObjective is the Objective segment for the line item's goal (#731): Conversions for
// WEBSITE_CONVERSIONS (#564 gap 5), else Traffic, since the line item's objective is always
// WEBSITE_CLICKS and X's default goal for it is link clicks. goal reaches the name only after
// NormalizeConversionGoal accepted it, so it is "" or WEBSITE_CONVERSIONS in any case.
func twitterNameObjective(goal string) string {
	if strings.EqualFold(strings.TrimSpace(goal), GoalWebsiteConversions) {
		return nameObjectiveConversions
	}
	return nameObjectiveTraffic
}

// composeTwitterCampaignName writes the name from its edition year, region, objective and
// Targeting segments; the other segments come from in. An empty year leaves the event name as it
// is (nameedition.EventName).
func composeTwitterCampaignName(in CampaignInput, year, region, objective, targeting string) string {
	event := nameedition.EventName(strings.ReplaceAll(in.EventName, "|", "-"), year)
	project := boundProject(in.Project)
	project = strings.ReplaceAll(project, "|", "-")
	funnel := "MoFU"
	if st := nameToken(in.StageToken); st != "" {
		funnel = st
	}
	return fmt.Sprintf("Events | %s | %s | %s | %s | Promoted Post | %s | %s", event, region, objective, targeting, project, funnel)
}

// preEditionTwitterCampaignName is the name buildTwitterCampaignName composed before #731, byte for
// byte: no edition year, and the Objective segment always Awareness.
func preEditionTwitterCampaignName(in CampaignInput) string {
	return composeTwitterCampaignName(in, "", nameregion.OfCodes(in.GeoTargets), nameObjectiveAwareness, targetingSegment(in.Tactic, in.SlotToken))
}

// globalRegionTwitterCampaignName is the name buildTwitterCampaignName composed before #728, byte
// for byte: the pre-#731 shape with the Region segment always Global.
func globalRegionTwitterCampaignName(in CampaignInput) string {
	return composeTwitterCampaignName(in, "", nameregion.Global, nameObjectiveAwareness, targetingSegment(in.Tactic, in.SlotToken))
}

// legacyTwitterCampaignName is the name buildTwitterCampaignName composed before #587, byte for
// byte: the tactic appended to "Prospecting", the Region segment always Global (#728 came later),
// no edition year and the Objective segment Awareness (#731 came later).
func legacyTwitterCampaignName(in CampaignInput) string {
	targeting := "Prospecting"
	for _, p := range []string{in.Tactic, in.SlotToken} {
		if p = nameToken(p); p != "" {
			targeting += " " + p
		}
	}
	return composeTwitterCampaignName(in, "", nameregion.Global, nameObjectiveAwareness, targeting)
}

// twitterCampaignNameFallbacks lists the other names a campaign for in may carry, leaving out any
// that equal current or an earlier entry: first the current shape under the other objective word
// (the goal comes from the request, so a retry may change it, #731), then, newest first, the names
// composed before #731, #728 and #587. CreateCampaign looks each up when current finds nothing, so
// such a retry reuses the campaign an earlier attempt created instead of creating a second one.
func twitterCampaignNameFallbacks(in CampaignInput, current string) []string {
	other := nameObjectiveConversions
	if twitterNameObjective(in.Goal) == nameObjectiveConversions {
		other = nameObjectiveTraffic
	}
	otherObjective := composeTwitterCampaignName(in, in.EditionYear, nameregion.OfCodes(in.GeoTargets), other, targetingSegment(in.Tactic, in.SlotToken))
	var out []string
	seen := map[string]bool{current: true}
	for _, n := range []string{otherObjective, preEditionTwitterCampaignName(in), globalRegionTwitterCampaignName(in), legacyTwitterCampaignName(in)} {
		if !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	return out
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

// nameToken trims and pipe-strips one label token, so it can never add a name segment.
func nameToken(s string) string {
	return strings.TrimSpace(strings.ReplaceAll(s, "|", "-"))
}

// boundProject trims the caller-supplied project name and caps its rune length.
// The data pipeline parses the campaign name for attribution and joins on the
// caller-supplied canonical project slug; see docs/api-catalog.md. CreateCampaign
// rejects an empty Project up front, so this always receives a non-empty value —
// it does not substitute a default (which would misattribute the campaign).
// Project is otherwise unbounded, so bounding it here keeps the composed campaign
// name from ballooning.
func boundProject(project string) string {
	project = strings.TrimSpace(project)
	if r := []rune(project); len(r) > maxProjectLen {
		project = string(r[:maxProjectLen])
	}
	return project
}

// validateEntityName enforces X's 255-rune entity-name limit on a FINAL composed
// campaign / line-item name. Even with EventName and Project individually bounded,
// the composed name (event + project + fixed template) can exceed 255, so it is
// checked here before any create call. kind is "campaign" or "line item".
func validateEntityName(kind, name string) error {
	if n := len([]rune(name)); n > maxEntityNameLen {
		return fmt.Errorf("invalid %s name: composed name is %d characters, exceeds X's %d-character limit", kind, n, maxEntityNameLen)
	}
	return nil
}

var spaceRe = regexp.MustCompile(`\s+`)

// redactURLForError reduces a URL to scheme+host+path for inclusion in an error
// message, so a validation error (which the dispatcher wraps and the orchestrator may
// persist) never carries the userinfo/query/fragment that can hold secrets. A value
// that can't be parsed as an absolute URL is reported as an opaque placeholder rather
// than echoed raw.
// The PATH is dropped along with the query and fragment, which is where this
// diverges from the googleads redactor it otherwise mirrors. That redactor keeps the
// path, and keeping it was defensible while the only URL reaching here was a
// registration URL an operator typed. It is not defensible now: the tweetText path
// screens ARBITRARY caller copy, and a magic-link or reset credential lives in a path
// segment (`https://example.com/reset/<secret>`) at least as often as in a query
// parameter. The knowledge base states the test this fails —
// `caller-url-must-be-redacted-before-errors-steps-and-snapshots`: reproduce a
// component only when it is BOTH structurally incapable of holding a secret AND
// load-bearing for the diagnosis. A path is capable; a host is not, and the host is
// what tells the operator WHICH link to fix, so scheme+host is exactly the line.
//
// Dropping more can only be safe — the cost is a less specific error, never a leak —
// so this applies to every caller in the package rather than only the new branches,
// because a redactor whose strength depends on which caller reached it is one nobody
// can reason about. The same change is worth making in the googleads client; it is not
// made here because that client's URLs do not flow into published text.
func redactURLForError(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || !u.IsAbs() || u.Hostname() == "" {
		if err == nil && u.Scheme != "" && u.Host != "" {
			return u.Scheme + "://" + u.Host
		}
		return "(redacted)"
	}
	return u.Scheme + "://" + u.Host
}

// validateRegistrationURL ensures a user-supplied registration URL is an absolute
// http/https URL with a real host, before any mutating call. In the manual-tweet
// workflow (TweetID omitted) this URL is surfaced (sanitized, via displayTwitterUtmURL)
// as the destination the operator attaches manually, and url.Parse alone is far too
// permissive: url.Parse("") succeeds (yielding a query-only "?utm_source=..." string),
// relative URLs are accepted, and "https://:443/x" parses with an empty Hostname().
// Mirrors validateRegistrationURL in the reddit/linkedin clients: TrimSpace, require
// IsAbs()+Hostname()!="", scheme http/https.
func validateRegistrationURL(raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return fmt.Errorf("registration URL is required")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		// Do NOT echo the raw URL (it may carry secrets in userinfo/query/fragment) —
		// the message and the wrapped url.Error can both be persisted.
		return fmt.Errorf("registration URL %q is not a valid URL", redactURLForError(raw))
	}
	// Require a real host: url.Parse accepts "https://:443/path" (Host=":443")
	// where Hostname() is empty, so check Hostname() not just Host.
	if !u.IsAbs() || u.Hostname() == "" {
		return fmt.Errorf("registration URL %q must be absolute (include scheme and host)", redactURLForError(raw))
	}
	// Reject embedded userinfo (user[:password]@host): an ad destination never needs
	// URL credentials, and forwarding them downstream would leak a basic-auth secret.
	// Mirrors the reddit/meta clients' validators.
	if u.User != nil {
		return fmt.Errorf("registration URL %q must not contain embedded credentials (userinfo)", redactURLForError(raw))
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		return nil
	default:
		return fmt.Errorf("registration URL %q must use an http or https scheme, got %q", redactURLForError(raw), u.Scheme)
	}
}

// credentialQueryKeys names registration-URL query KEYS whose value is authentication
// material rather than routing. Keys are compared case-insensitively with `-`, `_` and
// `.` removed, so `access-token`, `Access_Token` and `accesstoken` are one entry.
//
// This is a DENYLIST, deliberately, and the reviewer's stricter suggestion — allow only
// modeled routing params — was considered and rejected: the registration URL belongs to
// whoever wrote the brief, and the routing params real LF event pages use (`ref`,
// `lang`, `discount`, tracking ids of a dozen vendors) cannot be enumerated in advance.
// An allowlist would reject working briefs, and the operator's only recourse would be
// to drop a parameter the page needs. A denylist inverts that: it fails the create for
// the shapes that are credentials under any reading, and passes everything else.
//
// The asymmetry is the point. A false positive is a pre-mutation rejection naming the
// key, which an operator fixes in seconds. A false negative publishes a live credential
// to X Ads Manager and to every viewer of the ad, permanently. So where a name is
// arguable, it is listed. Names that are NOT listed, having been weighed: `code` and
// `pin`, because `?code=SAVE20` is an ordinary discount parameter on an LF events page
// and rejecting it would break real briefs — an OAuth authorization code, the credential
// reading of `code`, is single-use and scoped to a redirect that has already happened.
var credentialQueryKeys = map[string]struct{}{
	"token": {}, "accesstoken": {}, "idtoken": {}, "refreshtoken": {}, "authtoken": {},
	"apitoken": {}, "sessiontoken": {}, "bearertoken": {},
	"secret": {}, "clientsecret": {}, "consumersecret": {}, "apisecret": {},
	"key": {}, "apikey": {}, "privatekey": {}, "sharedkey": {}, "secretkey": {},
	"password": {}, "passwd": {}, "pwd": {}, "pass": {},
	"auth": {}, "authorization": {}, "bearer": {}, "credential": {}, "credentials": {},
	"session": {}, "sessionid": {}, "sid": {},
	"sig": {}, "signature": {}, "hmac": {}, "jwt": {},
}

// credentialQuerySubstrings are the fragments that make a key a credential WHEREVER
// they appear in it, and they exist because an exact-name set is the wrong shape for
// this problem: credential parameters compose. `secret_token`, `access_key`,
// `oauth_token`, `csrf_token` and `x_request_signature` are all obvious credentials
// and none of them is an entry above, so an exact lookup passed every one of them
// through to publication. Enumerating compounds does not converge — the vocabulary
// is small but the combinations are not — so the fragments are matched instead.
//
// Only fragments that are unambiguous as a COMPONENT are listed. That is why `key`,
// `auth`, `sig`, `pass` and `session` are absent here and stay exact-only above:
// each is a substring of ordinary words a registration page really does use
// (`keyword`, `bypass`, `design`, `oauth` itself), and matching them anywhere would
// reject working briefs. `key` is instead handled by the suffix rule below, which is
// the one shape that carries a credential reading without those collisions.
//
// `sessionid` is the compound form of one of those exact-only names, and it is listed
// here rather than left to the exact set because the two standard spellings of a web
// session cookie carried into a URL — `JSESSIONID` and `ASP.NET_SessionId` — normalize
// to `jsessionid` and `aspnetsessionid`, neither of which is an exact entry. Unlike
// bare `session`, the full `sessionid` has no ordinary-word collision: it is not a
// substring of any routing parameter an event page uses.
// `sessid` is listed for the same reason and covers the third standard spelling the
// pair above misses: PHP's `PHPSESSID` normalizes to `phpsessid`, which contains
// neither `sessionid` nor any exact entry. It has no ordinary-word collision either.
// `cookie` is here on the same footing: a query parameter carrying a cookie by any
// name — `auth_cookie`, `session_cookie`, `cookie` — is carrying the session itself,
// and no ordinary English word contains it.
//
// `csrf`, `xsrf` and `saml` close the last standard names the other tiers all miss.
// `csrf_token` and `x_csrf_token` were already caught by `token`, but the bare
// `_csrf` that Rails, Spring Security and Express all emit normalizes to `csrf` —
// no exact entry, no listed fragment, not a component — and `SAMLResponse` carries a
// signed assertion in a single parameter that matches nothing above. All three are
// safe as fragments: no ordinary English word and no routing parameter an events page
// uses contains any of them.
var credentialQuerySubstrings = []string{
	"token", "secret", "password", "passwd", "credential",
	"signature", "hmac", "jwt", "bearer", "oauth",
	"authorization", "assertion", "sessionid", "sessid", "cookie",
	"csrf", "xsrf", "saml",
}

// credentialQueryComponents are credential names that are unambiguous as a WHOLE
// separator-delimited component but not as a substring. They exist because folding the
// separators away before matching loses the boundary that makes them safe to judge:
// `auth_cookie` and `connect.sid` normalize to `authcookie` and `connectsid`, which are
// not exact entries and contain no listed fragment, so both passed the screen and would
// have been published. Matching them as substrings instead is not an option — `auth` is
// inside `author` and `sid` is inside `aside`, `subsidy` and `president`, all of which a
// registration page really can use. Splitting the ORIGINAL key on its separators and
// testing each component gives the exactness without the collisions: `author` is one
// component and does not match, `auth_cookie` is two and does.
//
// `session`, `pass`, `sig` and `key` are deliberately NOT here even though they are in
// the exact set. This is an EVENTS service: `session_title`, `session_track` and
// `day_pass` are real parameters on a conference registration page, and promoting those
// words to component matches would refuse working briefs — the one cost the denylist
// shape exists to avoid. They stay exact-only, matching the whole key or nothing.
var credentialQueryComponents = map[string]struct{}{
	"auth": {}, "sid": {}, "pwd": {}, "passwd": {},
}

// credentialKeyQualifiers are the words that turn a bare `key` COMPONENT into a
// credential, when one stands immediately in front of it.
//
// The `…key` suffix tier only fires on a name that ENDS in `key`, which is how
// `api_key_LEAK` and `access_key_AKIAIOSFODNN7` — a key name with the credential's own
// value appended, the single most common way an exported link spells one — cleared the
// screen entirely and were published. Round 10 found that and left it open, reasoning
// that closing it meant promoting `key` to a component match, which would refuse
// `key_metrics` and `key_takeaways`: real parameters on a real conference page.
//
// That was the wrong shape for the fix, not a reason to leave the hole. `key` alone is
// ambiguous; `api key`, `access key`, `secret key` are not, in any spelling, on any page.
// So the rule is about the PAIR: a `key` component qualified by one of these words
// directly before it. `key_metrics` has no qualifier in front of `key` and still passes,
// `sort_key` is still caught by the suffix tier, and nothing here needs a new judgement
// call about ordinary English.
var credentialKeyQualifiers = map[string]struct{}{
	"api": {}, "access": {}, "secret": {}, "private": {}, "shared": {},
	"signing": {}, "consumer": {}, "client": {}, "app": {}, "master": {},
	"encryption": {}, "session": {}, "auth": {},
}

// credentialQueryKeyComponentSplitter splits a query key on the separators a compound
// name is spelled with, so each part can be tested against credentialQueryComponents.
var credentialQueryKeyComponentSplitter = func(r rune) bool {
	return r == '-' || r == '_' || r == '.'
}

// benignKeySuffixWords are the ordinary English words that end in "key" and would
// otherwise be caught by the suffix rule. A query parameter whose normalized name
// ends in "key" is a credential in every spelling that matters — `api_key`,
// `access_key`, `auth_key`, `signing_key`, `consumer_key` — and enumerating those
// prefixes has the same non-convergence problem as the compounds above. These are
// the false positives that rule would otherwise produce.
var benignKeySuffixWords = map[string]struct{}{
	"key": {}, "monkey": {}, "donkey": {}, "turkey": {}, "hockey": {},
	"jockey": {}, "whiskey": {}, "mickey": {}, "lackey": {},
}

// credentialQueryKeyNormalizer folds the separators a query key can be spelled with, so
// one denylist entry covers every spelling of the same name.
var credentialQueryKeyNormalizer = strings.NewReplacer("-", "", "_", "", ".", "")

// isCredentialQueryKey reports whether a query KEY names authentication material.
// It reads the key four ways, in order of how specific the evidence is: the exact
// denylist, an unambiguous credential fragment anywhere in the name, a credential word
// standing as a whole separator-delimited component, and finally the "…key" suffix. The
// bare word `key` is itself in the exact set, so the benign-word map below it never has
// to decide that case.
//
// The component pass reads the ORIGINAL key, not the normalized one — folding `-`, `_`
// and `.` away is what destroys the boundaries it needs. That is why it sits here rather
// than being expressed as more entries in either set above: `auth_cookie` and
// `connect.sid` are credentials, `author` and `aside` are not, and only the separators
// tell them apart.
func isCredentialQueryKey(key string) bool {
	_, bad := credentialQueryKeyMatch(key)
	return bad
}

// credentialQueryKeyMatch reports the same verdict as isCredentialQueryKey and, with it,
// the TERM that produced the verdict — always a literal from one of the fixed lists
// above, never a slice of the caller's key.
//
// That distinction is the whole reason this function exists. Naming the offending
// parameter is what makes the refusal actionable, but the key is caller-controlled free
// text, and a NAME can hold a secret as easily as a value can: `?oauth_token_<secret>=x`
// classifies on `oauth` and then reproduces the secret in the error, which reaches the
// dispatcher, the campaign's persisted Steps and the service log. Truncating to 40 runes
// bounds that; it does not redact it, and a credential prefix is still credential
// material.
//
// So the error names OUR word, not THEIR key — the same default-deny shape as
// `safeCause` in `internal/platform/hubspot/client.go`, and the same rule the knowledge
// base states: reproduce a component only when it is both structurally incapable of
// holding a secret and load-bearing for the diagnosis. A fixed vocabulary entry is
// structurally incapable, because we wrote it. It stays load-bearing because the
// operator finds the parameter by searching their own URL for that word, which is
// exactly how they would have used the key itself.
func credentialQueryKeyMatch(key string) (string, bool) {
	norm := strings.ToLower(credentialQueryKeyNormalizer.Replace(key))
	if norm == "" {
		return "", false
	}
	if _, bad := credentialQueryKeys[norm]; bad {
		// The exact tier is the one case where the term IS the whole (normalized) key,
		// so naming it gives up nothing.
		return norm, true
	}
	for _, frag := range credentialQuerySubstrings {
		if strings.Contains(norm, frag) {
			return frag, true
		}
	}
	parts := strings.FieldsFunc(strings.ToLower(key), credentialQueryKeyComponentSplitter)
	for _, part := range parts {
		if _, bad := credentialQueryComponents[part]; bad {
			return part, true
		}
	}
	// A qualified `key` component, wherever it sits in the name — this is what catches
	// `api_key_LEAK` and `access_key_AKIA…`, where the value is appended to the name and
	// the `…key` suffix tier below therefore never fires. The returned term is built from
	// two literals this file declares, so it is still our vocabulary and not the caller's
	// bytes.
	for i := 1; i < len(parts); i++ {
		if parts[i] != "key" {
			continue
		}
		if _, ok := credentialKeyQualifiers[parts[i-1]]; ok {
			return parts[i-1] + "_key", true
		}
	}
	if strings.HasSuffix(norm, "key") {
		if _, benign := benignKeySuffixWords[norm]; !benign {
			return "key", true
		}
	}
	return "", false
}

// rejectCredentialQueryParams refuses ONE URL that carries a credential-like query
// parameter. Callers on the create path go through rejectCredentialQueryParamsInText
// below, which applies this to every URL in the composed tweet before any mutating call.
//
// The gate exists because that path is the one that PUBLISHES the URL. buildTwitterUTMURL
// keeps the brief's pre-existing query verbatim — it has to, since dropping a routing
// param would send real ad traffic to the wrong page — and the result goes into the text
// of a tweet, visible in X Ads Manager and to anyone the ad reaches. validateRegistrationURL
// rejects userinfo, which is the other place a URL hides a secret, but says nothing about
// the query; a `?token=...` therefore travelled all the way to publication. Documenting
// "do not put secrets in the registration URL" does not stop a brief that already has one.
//
// Deliberately NOT applied to the other two workflows. When TweetID is set, or when
// neither TweetID nor TweetText is, the only URL this client emits is displayTwitterUtmURL's,
// which strips the pre-existing query outright — nothing is published and nothing is
// persisted, so rejecting those briefs would fail a create for an exposure that cannot
// occur. The error names the KEY and never the value: a key name is not itself a secret,
// and it is what the operator needs in order to fix the brief.
func rejectCredentialQueryParams(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		// Unreachable in the create flow — validateRegistrationURL has already parsed
		// this value — but fail CLOSED rather than treating an unparseable URL as
		// having no query, which would hand this helper's guarantee to a caller that
		// reordered the two checks.
		return fmt.Errorf("URL %q in the tweet text could not be parsed to check for credential parameters", redactURLForError(raw))
	}
	// url.Values.Query() DISCARDS the error ParseQuery returns, and returns whatever
	// pairs it managed to decode. A query Go refuses to decode — an unescaped `;`
	// separator, a `%zz` escape — therefore arrives here as an empty or partial map,
	// every unparsed pair invisible, and the URL is published anyway. Parsing
	// explicitly and failing CLOSED is the only reading that keeps the guarantee:
	// a query this gate could not read in full is a query it cannot clear.
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return fmt.Errorf("the query of URL %q in the tweet text could not be parsed, so it cannot be screened for credentials before the tweet is published; fix or remove the URL's query string, or supply an explicit tweetId instead of tweetText", redactURLForError(raw))
	}
	// USERINFO is refused outright, before the query is read at all. validateRegistrationURL
	// already rejects `https://user:password@host/...` for the registration URL, but a link
	// the caller pasted into their own copy never passes through that validator, and this
	// gate screened only the query — so an embedded credential with no query string at all
	// was published verbatim. The password is the secret and the username is close enough
	// to one that neither is named; the URL is redacted, which is what the operator needs
	// to find the offending link without this error becoming the leak it exists to prevent.
	if u.User != nil {
		return fmt.Errorf("URL %q in the tweet text carries embedded userinfo credentials and would be PUBLISHED verbatim in the authored tweet; remove the credentials from the link, or supply an explicit tweetId instead of tweetText", redactURLForError(raw))
	}
	named := queryKeysWrittenWithAValue(u.RawQuery)
	for key := range q {
		term, bad := credentialQueryKeyMatch(key)
		if !bad {
			continue
		}
		// A key written as `name=value` is a parameter name, so the refusal can point at
		// it — but by the WORD that classified it, never by the caller's spelling. A name
		// is free text and can carry a secret itself (`?oauth_token_<secret>=x`); the
		// matched term is a literal from this file's own lists and cannot. A key with no
		// `=` behind it is not a name at all — the whole component landed in the key
		// position — so that shape names no term and redacts the URL instead.
		if named[key] {
			return fmt.Errorf("the tweet's URL carries a query parameter whose name contains %q, which looks like a credential and would be PUBLISHED verbatim in the authored tweet; remove it from the registration URL and from your tweet copy, or supply an explicit tweetId instead of tweetText", term)
		}
		return fmt.Errorf("URL %q in the tweet text ends in a bare query component that looks like a credential and would be PUBLISHED verbatim in the authored tweet; remove it from the link, or supply an explicit tweetId instead of tweetText", redactURLForError(raw))
	}
	return credentialFragmentError(raw, u)
}

// credentialFragmentError screens a URL's FRAGMENT with the same key test the query got.
// The fragment is not a second-order concern here: the OAuth implicit flow delivers its
// bearer token in exactly this position — `https://app.example.org/cb#access_token=…` —
// so a pasted post-login URL carries the live token after the `#` and nothing before it.
// The query screen never saw that URL's credential because the URL has no query.
//
// A fragment with NO `=` is screened as one whole component rather than waved through.
// It used to pass unconditionally, on the reasoning that a section anchor is not a
// credential and refusing one would fail a working brief. That reasoning was sound while
// buildTwitterUTMURL stripped the fragment — the registration URL's fragment was never
// published, so the exemption had no publish path behind it. Now that the fragment IS
// published verbatim (it decides where the click lands), `#access_token` or `#jwt`
// standing alone would go out in the tweet unexamined. The classifier answers the anchor
// case correctly on its own: `#register`, `#agenda-day-2`, `#speakers`, `#sessions` and
// `#session-track` all clear it. A bare `#session` does not, and that is the one
// realistic anchor this costs — the fail-closed direction is the right one when the
// alternative is publishing a bearer token.
//
// This catches credential-NAMED shapes, not every credential: the classifier is a
// denylist over names, so a raw `#eyJhbGciOi…` with no recognizable word in it still
// passes. Narrowing that would mean guessing at token SHAPES, which fails working briefs
// for anything that looks sufficiently random.
//
// A fragment Go cannot decode fails CLOSED for the same reason the query does; an
// unreadable fragment is one this gate cannot clear.
func credentialFragmentError(raw string, u *url.URL) error {
	frag := u.Fragment
	if frag == "" {
		return nil
	}
	if !strings.Contains(frag, "=") {
		if isCredentialQueryKey(frag) {
			// Named as a CATEGORY and never echoed: with no `=`, the whole fragment
			// landed in the key position, so its text may BE the credential. Same
			// split the query and the valued-fragment path apply.
			return fmt.Errorf("URL %q in the tweet text carries a bare fragment that looks like a credential and would be PUBLISHED verbatim in the authored tweet; remove it from the link, or supply an explicit tweetId instead of tweetText", redactURLForError(raw))
		}
		return nil
	}
	f, err := url.ParseQuery(frag)
	if err != nil {
		return fmt.Errorf("the fragment of URL %q in the tweet text could not be parsed, so it cannot be screened for credentials before the tweet is published; fix or remove the URL's fragment, or supply an explicit tweetId instead of tweetText", redactURLForError(raw))
	}
	// The name-vs-category split the query gets applies here for the same reason and with
	// the same force: `#eyJhbGciOi…` is one bare component whose whole text is the token,
	// so it is named as a category and never echoed.
	named := queryKeysWrittenWithAValue(frag)
	for key := range f {
		term, bad := credentialQueryKeyMatch(key)
		if !bad {
			continue
		}
		if named[key] {
			return fmt.Errorf("the tweet's URL carries a fragment parameter whose name contains %q, which looks like a credential and would be PUBLISHED verbatim in the authored tweet; remove it from the link, or supply an explicit tweetId instead of tweetText", term)
		}
		return fmt.Errorf("URL %q in the tweet text carries a bare fragment component that looks like a credential and would be PUBLISHED verbatim in the authored tweet; remove it from the link, or supply an explicit tweetId instead of tweetText", redactURLForError(raw))
	}
	return nil
}

// queryKeysWrittenWithAValue reports which of a raw query's decoded keys were actually
// written in `name=value` form. url.ParseQuery cannot answer this: it yields the empty
// string for the value of both `?token=` and `?token`, and those two are not the same
// risk — the first names a parameter whose value the parser holds separately, the second
// is one opaque run that the parser had no choice but to file under "key".
//
// Components are split the way net/url splits them (on `&` alone; a `;` is a parse error
// upstream, which this gate has already failed closed on), and names are unescaped the
// same way, so a key that reaches this map is the same string ParseQuery produced. An
// unescapable name is simply left out — it cannot match a parsed key, and omission is
// the fail-closed direction here: the key goes unnamed rather than being reproduced.
// A key is reported true only when EVERY occurrence of it was written `name=value`. One
// `=` anywhere used to be enough, and that is a leak: `?oauth_token_SECRET&oauth_token_SECRET=x`
// decodes to a single key, the valued occurrence marked it renderable, and the error then
// reproduced a string whose BARE occurrence is the whole credential. A duplicated key is a
// strange thing for a brief to carry, which is exactly the point — the one shape that
// defeats the check is the one nobody writes by accident. Requiring every occurrence to be
// named costs nothing on ordinary input, where a key appears once.
func queryKeysWrittenWithAValue(rawQuery string) map[string]bool {
	named := make(map[string]bool)
	bare := make(map[string]bool)
	for _, component := range strings.Split(rawQuery, "&") {
		name, _, hasEq := strings.Cut(component, "=")
		decoded, err := url.QueryUnescape(name)
		if err != nil {
			continue
		}
		if hasEq {
			named[decoded] = true
			continue
		}
		bare[decoded] = true
	}
	for key := range bare {
		delete(named, key)
	}
	return named
}

// rejectCredentialQueryParamsInText screens EVERY URL in a composed tweet, and is the
// gate that actually runs on the create path. Screening only the registration URL was
// a gap the moment it was written: composeTweetText publishes the caller's own copy
// verbatim alongside the destination URL, so a second link pasted into tweetText —
// exactly the shape that carries a session token, because it is the one copied out of
// a logged-in browser — reached X without ever passing the check.
//
// It runs on the COMPOSED text rather than on the inputs separately so the thing
// screened is the thing published, byte for byte. A future change to how the text is
// assembled cannot route a URL around the gate, because the gate no longer knows or
// cares which input a URL came from.
//
// URLs are found with tweetURLRe, the same scanner weightedTweetLen uses — but WITHOUT
// the boundary rule that findTweetURLRuns applies, because the two answer different
// questions. findTweetURLRuns answers "what will X wrap in a t.co link", and dropping a
// run glued to a preceding letter or digit is right for weighting and for matching the
// destination. This screen answers "what bytes are we about to PUBLISH", and an
// unlinkified credential is published just the same — visible in the copy, in X Ads
// Manager, and to everyone the ad reaches.
//
// The two sets diverge on exactly one shape, and it is a shape real copy has: a missing
// space after a word. `Register herehttps://host/r?access_token=…` is one keystroke from
// ordinary. For a DOTTED host the scheme-less pass below happened to rescue it — the
// authority inside the run starts after `//`, which is a bounded position — but a DOTLESS
// host has no dot for schemelessScreenRunRe to match on, so `foohttps://intranet/x?api_key=…`
// went out unscreened. That is the `https://sup3r-s3cret/` shape the knowledge base names
// outright: a well-formed absolute URL whose entire content is the token, in the host.
//
// Screening the unbounded set is a strict WIDENING of what gets checked, so the only thing
// it can produce that the narrow set did not is a REFUSAL — never a publication. That is
// the same direction urlRunStartIsBounded's own comment accepts for `caféhttps://…`.
func rejectCredentialQueryParamsInText(text string) error {
	for _, raw := range findScreenURLRuns(text) {
		if err := rejectCredentialQueryParams(trimTweetURLPunct(raw)); err != nil {
			return err
		}
	}
	for _, raw := range findSchemelessScreenRuns(text) {
		// Parsed as https so net/url reads the authority as an authority; the tweet is
		// published with the caller's own bytes either way, and which scheme X resolves
		// a bare host to has no bearing on whether its query names a credential.
		if err := rejectCredentialQueryParams("https://" + trimTweetURLPunct(raw)); err != nil {
			return err
		}
	}
	return nil
}

// schemelessScreenRunRe matches a scheme-less link that carries a query or a fragment:
// a dotted host with an alphabetic TLD, optional path, and then a `?` or `#` with
// something after it.
//
// X linkifies `www.events.example/r?access_token=…` and bare `events.example/r?…` just as
// it linkifies an `https://` one, and publishes it to the promoted-tweet audience the same
// way — but tweetURLRe requires a scheme, so the pre-publication screen never inspected
// either, and an operator who pastes a scheme-less link out of their logged-in browser
// had no guard at all.
//
// The `?`/`#` requirement is the whole of what keeps this from misfiring on prose. This
// screen only ever asks whether a QUERY OR FRAGMENT parameter names a credential, so a
// run with neither has nothing for it to read; requiring one means `see agenda.md`,
// `v1.2`, `Node.js` and every other dotted token in ordinary copy are never candidates.
// Over-matching here costs a refusal the operator can fix by deleting a parameter;
// under-matching costs a published credential.
//
// The host has two shapes, and the first version of this pattern had only half of one.
// Requiring the final label to be `[a-z]{2,}` read as "a TLD is a word", which let two
// perfectly linkifiable forms straight through: a dotted-quad IPv4 host, whose final
// label is numeric, and a punycode IDN like `events.xn--p1ai`, whose final label carries
// digits and hyphens — and `xn--` is how EVERY internationalized TLD is spelled on the
// wire, so that was not an exotic case but the entire non-Latin web. Both are matched
// now. The TLD still has to START with a letter, which is what keeps `v1.2?` out, and
// the IPv4 alternative is a separate branch rather than a loosening of the general one.
//
// Not covered, deliberately: a scheme-less BRACKETED IPv6 host (`[2001:db8::1]/r?t=…`).
// X does not linkify that form, so it is not published as a link, and admitting `[` here
// would collide with the markdown-link convention the scheme-ful scanner already has to
// reason about.
//
// Also not covered, and this one is a DIVERGENCE from the snapshot redactor rather than a
// gap in both: a scheme-less link with a path and NO query or fragment
// (`events.example/reset/SECRET`). internal/dispatch's schemelessPathSnapshotRunRe does
// match that shape. The two sides are kept in step on what a link LOOKS like — the host
// production, the letter-initial TLD, the punycode and IPv4 forms — and deliberately not
// on what to do about one, because their cost directions are opposite. That pattern's only
// discriminator is a slash, and a slash is everywhere in prose; over-matching it on the
// redactor's side loses a fragment of the operator's own copy from a diagnostic snapshot,
// while over-matching it HERE refuses a brief X would have published, which no retry
// fixes. This screen also has nothing to read in such a run: it asks whether a QUERY OR
// FRAGMENT parameter names a credential, and a path-only run has neither. Adding it would
// buy refusals and no new detection.
var schemelessScreenRunRe = regexp.MustCompile(
	`(?i)(?:\d{1,3}(?:\.\d{1,3}){3}|[a-z0-9@][a-z0-9._~%+-]*\.[a-z][a-z0-9-]+)` +
		`(?::\d+)?(?:/[^\s<>。、！？，：；]*)?[?#][^\s<>。、！？，：；]+`,
)

// schemelessUserinfoRunRe matches the OTHER scheme-less shape that carries a credential:
// `user:password@host.tld`, with or without a query.
//
// The pattern above requires a `?` or `#`, because a query is the only thing it reads.
// Userinfo is not in the query, so `bob:pw@events.example` — no query at all — was
// screened by nothing, while the scheme-ful `https://bob:pw@events.example` beside it was
// refused outright. The password is published verbatim either way; whether X renders the
// run as a link does not change that the bytes go out in the tweet.
//
// The COLON in the userinfo is the whole discriminator, and it has to be there. Without
// it this pattern matches `bob@events.example` — an ordinary email address, which is a
// shape real tweet copy has constantly, and refusing those would make the screen worse
// than the hole it closes. `user:password@host` is the RFC 3986 userinfo production with
// a password in it; nothing else in prose looks like that. A userinfo with no colon
// carries no password and is not matched.
//
// The colon is not QUITE the whole discriminator, and the gap is one this service's own
// copy walks into constantly: a clock. `keynote 14:00@events.example` and
// `session 9:30@main.stage` are the userinfo production byte for byte, and an events
// platform writes that sentence every day. See userinfoRunIsClockShaped.
//
// The username class before the colon is RFC 3986's userinfo alphabet (unreserved,
// pct-encoded and the sub-delims `!$&'()*+,;=`), kept in step with pkg/redact's
// schemelessUserinfoSnapshotRunRe: a narrower class let `admin!:pw@events.example` through.
// The FIRST character must be unreserved, so a clock opened by prose punctuation —
// `Keynote (14:00@main.stage)`, `*9:30@main.stage*` — is matched from its first digit and
// still reads as a clock. A username made ONLY of sub-delims (`!:pw@host`), or a BLANK one
// (`:pw@host`), is the second alternative — zero or more sub-delims — which must be followed
// directly by the colon. RE2 has no lookahead, so the required `:` after the group is what
// stops `(` in `(14:00@` from starting a match there.
// See redact.UsernameIsClock for the exact clock exemption.
var schemelessUserinfoRunRe = regexp.MustCompile(
	`(?i)(?:[a-z0-9._~%+-][a-z0-9._~%+!$&'()*,;=-]*|[!$&'()*,;=]*):[^\s<>@。、！？，：；]*@` +
		`(?:\d{1,3}(?:\.\d{1,3}){3}|[a-z0-9][a-z0-9._~%+-]*\.[a-z][a-z0-9-]+)` +
		`(?::\d+)?(?:/[^\s<>。、！？，：；]*)?`,
)

// schemefulRunMask blanks out every scheme-ful URL run in s, preserving byte offsets, so
// the scheme-less scan cannot re-report the tail of a link rejectCredentialQueryParamsInText
// has already screened.
//
// It masks the SAME set that screen covers — findScreenURLRuns, boundary rule not applied
// — and the two have to be kept that way. Mask less than the screen covers and the
// scheme-less pass re-reports an authority already checked; mask more and a run nothing
// screened is hidden from the pass that would have caught it. The boundary rule used to
// apply here, which put this helper in the first category: the unbounded run stayed
// visible, and for a dotted host the scheme-less pass caught its authority as a second
// line of defence. That rescue was real but incidental — it needed the host to contain a
// dot — and it is not what the mask is for.
func schemefulRunMask(s string) string {
	idx := tweetURLRe.FindAllStringIndex(s, -1)
	if idx == nil {
		return s
	}
	b := []byte(s)
	for _, m := range idx {
		for i := m[0]; i < m[1]; i++ {
			b[i] = ' '
		}
	}
	return string(b)
}

// findSchemelessScreenRuns returns the scheme-less candidate runs in text. Offsets in the
// mask line up with the original byte for byte, so the substrings handed back are the
// caller's own bytes.
func findSchemelessScreenRuns(text string) []string {
	masked := schemefulRunMask(text)
	scans := []struct {
		re   *regexp.Regexp
		skip func(string) bool
	}{
		{re: schemelessScreenRunRe},
		{re: schemelessUserinfoRunRe, skip: userinfoRunIsClockShaped},
	}
	var runs []string
	for _, scan := range scans {
		for _, m := range scan.re.FindAllStringIndex(masked, -1) {
			if !urlRunStartIsBounded(masked, m[0]) {
				continue
			}
			run := text[m[0]:m[1]]
			if scan.skip != nil && scan.skip(run) {
				continue
			}
			runs = append(runs, run)
		}
	}
	return runs
}

// userinfoRunIsClockShaped reports whether a scheme-less userinfo run is a time of day, a
// score or a ratio written hard against a host rather than a credential pair.
//
// `keynote 14:00@events.example` parses as userinfo `14:00` on host `events.example`, and
// there is no syntax that separates it from `bob:pw@events.example`. What separates them
// is the shape of the pair, and the exact rule is redact.UsernameIsClock, shared with the
// snapshot redactor: an all-digit pair of at most two digits a side (a clock, a score `3:4`,
// a ratio), or a real clock behind any sub-delim except `+` (`Mon,9:30`). `2024:1234@…` is a
// numeric user ID and PIN and is refused.
//
// The narrower test — reject when only the username is numeric — was the first spelling
// and it gives up `9:hunter2@events.example` for nothing. The password must be digits too,
// which keeps that refusal.
//
// This is a REFUSAL path, so the cost direction is what decides it: a false positive here
// blocks a working brief before anything is created, and "keynote 14:00@…" is copy an
// events platform writes every day.
func userinfoRunIsClockShaped(run string) bool {
	at := strings.IndexByte(run, '@')
	if at < 0 {
		return false
	}
	userinfo := run[:at]
	colon := strings.IndexByte(userinfo, ':')
	if colon < 0 {
		return false
	}
	return redact.UsernameIsClock(userinfo[:colon], userinfo[colon+1:])
}

// twitterUTMParams is the allowlist of utm_* params THIS client generates (the source
// of truth for both the real destination URL and the sanitized display copy).
// appendUTMToRawQuery adds the UTM pairs to a raw query string WITHOUT re-encoding the
// components already in it.
//
// The obvious implementation — ParseQuery, Set each UTM key, Encode — does not preserve
// what this URL's contract says it preserves. url.Values.Encode sorts the keys and
// re-escapes every value canonically, so `?ref=Acme%20Corp&x=1` comes back as
// `?utm_campaign=…&x=1&ref=Acme+Corp` with the order changed and `%20` rewritten to `+`.
// Both are equivalent to a spec-compliant server and neither is to a server that reads
// its raw query, and this is the AD'S REAL CLICK DESTINATION: it is the one URL in this
// package where a routing parameter arriving differently than the operator wrote it
// sends paid traffic to the wrong page. The concept file and the API catalog both
// promise these parameters survive verbatim, so the code has to keep them, not the
// promise has to be weakened.
//
// Pre-existing components are therefore copied as BYTES. Only a component whose decoded
// name collides with a UTM key this client is about to set is dropped — otherwise the
// destination would carry two `utm_source` values and X's click reporting would attribute
// against whichever one the landing page read first. Keys are emitted in a fixed order so
// the result is deterministic, which the tests depend on and a reader comparing two
// briefs does too.
//
// hsToken is the HubSpot token utmParams carries as utm_campaign, if any. It is already
// percent-encoded, so it is written as utm.HSTokenQueryValue gives it rather than escaped a
// second time (#734); blank leaves every value url.QueryEscape'd as before.
func appendUTMToRawQuery(rawQuery string, utmParams map[string]string, hsToken string) string {
	keys := make([]string, 0, len(utmParams))
	for k := range utmParams {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	tok := utm.HSTokenQueryValue(hsToken)
	added := make([]string, 0, len(keys))
	for _, k := range keys {
		v := url.QueryEscape(utmParams[k])
		if k == "utm_campaign" && tok != "" {
			v = tok
		}
		added = append(added, url.QueryEscape(k)+"="+v)
	}
	suffix := strings.Join(added, "&")

	if rawQuery == "" {
		return suffix
	}

	kept := make([]string, 0, strings.Count(rawQuery, "&")+1)
	dropped := false
	for _, component := range strings.Split(rawQuery, "&") {
		name, _, _ := strings.Cut(component, "=")
		// An unescapable name cannot be one of this client's own UTM names, so the
		// component is kept as bytes. ParseQuery has already cleared the whole query
		// above, so this is not the path that decides whether the URL is usable.
		if decoded, err := url.QueryUnescape(name); err == nil {
			if _, isUTM := utmParams[decoded]; isUTM {
				dropped = true
				continue
			}
		}
		kept = append(kept, component)
	}

	// Nothing collided, so the original query is not REASSEMBLED at all — it is used
	// exactly as written. Reassembly was the remaining gap in "byte for byte": splitting
	// on `&` and rejoining silently normalises a query's empty components, so `a=1&&b=2&`
	// came back as `a=1&b=2`. Equivalent to every parser, and still not what the contract
	// says, and still a rewrite of a destination nothing needed to rewrite. The filtering
	// path below runs only when a pre-existing `utm_*` key really has to be removed, and
	// it now keeps empty components too — they cannot name a UTM key.
	if !dropped {
		return rawQuery + "&" + suffix
	}
	return strings.Join(append(kept, added...), "&")
}

func twitterUTMParams(in CampaignInput) map[string]string {
	slug := in.EventSlug
	if slug == "" {
		slug = spaceRe.ReplaceAllString(strings.ToLower(in.EventName), "-")
	}
	campaign := in.HSToken
	if campaign == "" {
		campaign = slug
	}
	return map[string]string{
		"utm_source":   "twitter",
		"utm_medium":   "paid-social",
		"utm_campaign": campaign,
		"utm_term":     spaceRe.ReplaceAllString(strings.ToLower(in.EventName), "-"),
		"utm_content":  "promoted-tweet",
	}
}

// buildTwitterUTMURL builds the REAL destination URL sent to X as part of an
// authored tweet's text — the non-display counterpart of displayTwitterUtmURL
// below. It is not itself persisted raw: it is embedded in TweetText, and
// TweetText/Steps use the sanitized display form. validateRegistrationURL must
// be called before this — it does not re-validate.
//
// THE REGISTRATION URL'S PRE-EXISTING QUERY IS PUBLISHED VERBATIM, and that is a
// deliberate divergence from displayTwitterUtmURL, which strips it. The display
// form's job is safe PERSISTENCE, so it can afford to drop params; this one is
// the ad's actual click destination, and dropping a routing param would send
// real traffic to the wrong page. The consequence is that a brief's registration
// URL becomes publicly visible — in the tweet and in X Ads Manager — so it must
// not carry a secret (a ?token=... style credential). docs/api-catalog.md states
// the same constraint on the consumer-facing side.
//
// THE FRAGMENT IS PUBLISHED VERBATIM TOO, for the same reason as the query. It
// used to be dropped, on the reasoning that a fragment is never transmitted to a
// server and so cannot affect routing. That is true of the SERVER and false of the
// page: `#register` scrolls to and focuses the registration form, and a hash-router
// SPA reads the fragment as the ROUTE, so `https://events.example/#/register` with
// its fragment removed lands on the site's front page instead. Dropping it sent paid
// click traffic somewhere the brief did not ask for, and did it silently — the create
// succeeded and the destination looked right in every step we print.
//
// The exposure argument does not survive the comparison either: the fragment is one
// component of a URL this function already publishes whole. What actually protects it
// is the screen, not the strip — the composed text goes through
// rejectCredentialQueryParamsInText, whose credentialFragmentError arm refuses a
// credential-shaped fragment before any mutating call. Stripping the fragment HERE
// meant that arm never once saw the registration URL it was written for; it only ever
// examined links the operator typed into their own copy.
func buildTwitterUTMURL(in CampaignInput) (string, error) {
	u, err := url.Parse(strings.TrimSpace(in.RegistrationURL))
	if err != nil || !u.IsAbs() || u.Hostname() == "" {
		return "", fmt.Errorf("registration URL %q is not usable to build a destination URL", redactURLForError(in.RegistrationURL))
	}
	// u.Query() DISCARDS the error ParseQuery returns — the same trap
	// rejectCredentialQueryParams fails closed on, and it is WORSE here. There the
	// unreadable pairs were merely invisible to the screen; here they are invisible and
	// then OVERWRITTEN, because the re-encoded query replaces RawQuery wholesale. A
	// registration URL carrying `?ref=partner;session_token=...` would lose its routing
	// parameters silently, send real click traffic to the wrong page, and reach the
	// credential screen with nothing left to find. A query this function cannot read in
	// full is one it must not rewrite.
	if _, err := url.ParseQuery(u.RawQuery); err != nil {
		return "", fmt.Errorf("the query of registration URL %q could not be parsed, so the destination URL cannot be built without silently dropping its parameters; fix or remove the URL's query string", redactURLForError(in.RegistrationURL))
	}
	u.RawQuery = appendUTMToRawQuery(u.RawQuery, twitterUTMParams(in), in.HSToken)
	return u.String(), nil
}

// buildTwitterVariantUTMURL is buildTwitterUTMURL for tweet variant n (#564 gap 10): the same
// destination with utm_content=variant-N in place of promoted-tweet, as the other platforms tag
// their variants. validateRegistrationURL must be called before this.
func buildTwitterVariantUTMURL(in CampaignInput, n int) (string, error) {
	return buildTwitterUTMURLWithContent(in, variantUTMContent(n))
}

// buildTwitterUTMURLWithContent is buildTwitterUTMURL with utm_content set to content (a tweet
// variant's variant-N, or the website card's website-card).
func buildTwitterUTMURLWithContent(in CampaignInput, content string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(in.RegistrationURL))
	if err != nil || !u.IsAbs() || u.Hostname() == "" {
		return "", fmt.Errorf("registration URL %q is not usable to build a destination URL", redactURLForError(in.RegistrationURL))
	}
	if _, err := url.ParseQuery(u.RawQuery); err != nil {
		return "", fmt.Errorf("the query of registration URL %q could not be parsed, so the destination URL cannot be built without silently dropping its parameters; fix or remove the URL's query string", redactURLForError(in.RegistrationURL))
	}
	params := twitterUTMParams(in)
	params["utm_content"] = content
	u.RawQuery = appendUTMToRawQuery(u.RawQuery, params, in.HSToken)
	return u.String(), nil
}

// authoredTweetStatus renders, for a partial-failure error message, whether this
// call published a tweet — the one artifact in this flow a retry does NOT reuse.
// Empty when nothing was authored, so it appends nothing to the campaign/line-item
// status pair it sits beside.
//
// It names the id AND what to do with it. Authoring is unconditional (see Step 4):
// a retry that leaves tweetId empty re-runs it and publishes a SECOND tweet under
// the LF handle, while a retry that passes this id back as tweetId skips authoring
// entirely and promotes the tweet that is already live. Naming the id without that
// sentence left the operator to infer the one thing that decides between those two
// outcomes, which is how "the id is returned" gets read as "the retry reuses it".
func authoredTweetStatus(id string) string {
	if id == "" {
		return ""
	}
	return fmt.Sprintf(" / authored tweet %s PUBLISHED, not yet promoted — retry with tweetId=%s to promote it; retrying without it publishes a SECOND tweet", id, id)
}

// tweetURLRe matches the URL runs X replaces with a t.co link: an http/https
// scheme through to the next whitespace. Deliberately not a full URL grammar —
// see weightedTweetLen's best-effort note.
//
// CASE-INSENSITIVE because URI schemes are: RFC 3986 §3.1 makes `HTTPS://` the same
// scheme as `https://`, X wraps it the same way, and a case-sensitive pattern counted
// such a link at its raw length instead of 23 — rejecting, before the create, copy X
// would have accepted.
//
// The run also stops at a handful of characters that cannot appear unescaped in a URL
// and DO appear immediately after one: `<` and `>`, the plain-text convention for
// delimiting a bare link, and the CJK sentence punctuation that follows a link with no
// space in front of it. Trimming the tail is not enough for these — `…lfx.dev、そして`
// has the comma in the MIDDLE of the whitespace-delimited run, so a trailing trim never
// reaches it and the whole tail vanishes into the link's fixed 23. This is not
// hypothetical for LF: KubeCon China and Open Source Summit Japan briefs are written
// this way, and undercounting at the 280 boundary means the campaign and the line item
// are created before X refuses the tweet.
//
// The pattern carries NO `\b` in front of the scheme, and findTweetURLRuns applies the
// boundary itself. Go's `\b` is defined over `\w`, which INCLUDES `_`, so there is no
// word boundary between the `_` and the `h` of `_https://…` and the whole run went
// unmatched — a link written `_https://events.example/cb?access_token=…` (an underscore
// is how markdown italicises, and how a copied link arrives out of half the chat clients
// an operator pastes from) was neither screened before publication nor redacted out of
// the snapshot. RE2 has no lookbehind, so the boundary cannot live in the pattern;
// findTweetURLRuns checks the preceding rune against [A-Za-z0-9] instead, which is `\b`'s
// intent — do not match a scheme buried inside a longer word — with `_` counted as the
// delimiter it actually is.
var tweetURLRe = regexp.MustCompile(`(?i)https?://[^\s<>。、！？，：；]+`)

// urlRunStartIsBounded reports whether a run beginning at byte offset start in s is at a
// real boundary: the start of the text, or preceded by a character that is not an ASCII
// letter or digit. `_`, `-`, `.`, quotes and brackets are all delimiters here; only an
// ASCII alphanumeric in front of the run means it is part of a longer word.
//
// ASCII, not `unicode.IsLetter`. The wider test was the obvious spelling and it was wrong
// in exactly the place this file already knows about: CJK copy puts no space before a
// link. The stop set on both scanners lists `。`, `、`, `！`, `？`, `，`, `：`, `；`
// precisely because a CJK sentence ends without one — and then this helper turned around
// and treated the CJK word itself as proof the link was not a link, so
// `登録events.example/r?access_token=…` was dropped from the candidate set unscreened and
// published. A run cannot be "part of a longer word" when the script in front of it does
// not use spaces to make words in the first place.
//
// The cost of the narrowing is an accented Latin letter hard against a scheme —
// `caféhttps://…` is now treated as a link start where it was not before. That is not a
// shape real copy has, and the direction it errs in is a refusal, not a publication.
func urlRunStartIsBounded(s string, start int) bool {
	if start == 0 {
		return true
	}
	r, _ := utf8.DecodeLastRuneInString(s[:start])
	return !isASCIIAlphanumeric(r)
}

// isASCIIAlphanumeric reports whether r is one of A-Z, a-z or 0-9.
func isASCIIAlphanumeric(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
}

// findScreenURLRuns returns EVERY scheme-ful run in s, boundary rule not applied.
//
// This is the set the credential screen and schemefulRunMask work on. It is deliberately
// wider than findTweetURLRuns: a run X will not linkify is still a run X publishes, and
// the screen's question is what gets published rather than what gets wrapped in a t.co
// link. See rejectCredentialQueryParamsInText for the shape that divides the two.
//
// Keep both helpers reading from tweetURLRe here rather than letting either re-derive the
// match set — the difference between them must stay exactly the boundary rule, visible in
// one place, and not drift into two subtly different scanners.
func findScreenURLRuns(s string) []string {
	idx := tweetURLRe.FindAllStringIndex(s, -1)
	if idx == nil {
		return nil
	}
	runs := make([]string, 0, len(idx))
	for _, m := range idx {
		runs = append(runs, s[m[0]:m[1]])
	}
	return runs
}

// findTweetURLRuns returns the URL runs in s, applying the boundary rule tweetURLRe no
// longer carries. This is the LINKIFICATION set: what X wraps in a t.co link, used by the
// weighting and the destination match. The credential screen deliberately does NOT use it
// — see findScreenURLRuns.
func findTweetURLRuns(s string) []string {
	idx := tweetURLRe.FindAllStringIndex(s, -1)
	if idx == nil {
		return nil
	}
	runs := make([]string, 0, len(idx))
	for _, m := range idx {
		if !urlRunStartIsBounded(s, m[0]) {
			continue
		}
		runs = append(runs, s[m[0]:m[1]])
	}
	return runs
}

// tweetURLTrailingPunct is the trailing punctuation a URL run absorbs but a link does
// not own: the sentence the URL sits in ends after the link, not inside it.
//
// The characters that end a run OUTRIGHT — `<`, `>` and the CJK sentence marks — are not
// listed here; tweetURLRe excludes them from the run in the first place, because those
// arrive mid-run rather than at the tail. See its comment.
const tweetURLTrailingPunct = `.,;:!?'"`

// trimTweetURLPunct gives back the part of a matched run that is actually the link.
//
// `\S+` runs to the next whitespace, so "see https://lfx.dev." hands back a match with
// the full stop glued on. That miscounts in BOTH directions around the 280 boundary —
// the period is absorbed into the fixed t.co weight instead of being counted as its own
// character — and it hands a trailing `.` or `)` to url.Parse in the credential screen.
//
// This is the deliberate opposite of sanitizeSnapshotText's greedy run in
// internal/dispatch/creds.go, and the two must not be made to match. There, over-reach
// fails SAFE: a character too many is one more character redacted out of a snapshot.
// Here it fails unsafe in both directions — a false pre-create rejection of valid copy,
// or a create that X then refuses after the campaign and line item exist.
//
// A closing bracket is trimmed only when the run has no matching opener, so a genuine
// parenthesised URL keeps the bracket that belongs to it.
//
// The walk is by RUNE, not by byte. A byte-wise loop could only ever trim the ASCII set,
// because every character in tweetURLTrailingPunct outside it is multi-byte and its last
// byte matches nothing; worse, comparing a single byte of a multi-byte character against
// an ASCII table is a comparison against a fragment of a character.
func trimTweetURLPunct(run string) string {
	for len(run) > 0 {
		last, size := utf8.DecodeLastRuneInString(run)
		switch {
		case strings.ContainsRune(tweetURLTrailingPunct, last):
		case last == ')' && strings.Count(run, "(") < strings.Count(run, ")"):
		case last == ']' && strings.Count(run, "[") < strings.Count(run, "]"):
		case last == '}' && strings.Count(run, "{") < strings.Count(run, "}"):
		default:
			return run
		}
		run = run[:len(run)-size]
	}
	return run
}

// weightedTweetLen counts s the way X counts a Tweet's length: EVERY http/https
// URL in s is counted at the fixed tcoURLWeight rather than its literal rune
// length, because X wraps every URL it finds — not only the destination URL this
// client appends — to a t.co link of that weight.
//
// Scanning s is the point, and is what the helper's contract always claimed. An
// earlier revision discounted only URLs the caller passed in, so a URL the
// operator had typed into their OWN copy was counted at full rune length: copy
// composed to the documented rule, and accepted by X, was rejected before the
// create. Counting every occurrence rather than the first matters for the same
// reason — X weights each one.
//
// Every OTHER rune is weighted by X's published weighted-ranges rule rather than
// counted as one: a codepoint inside tweetWeightOneRanges costs 1 and everything
// else costs 2, and an emoji presentation sequence costs 2 in total however many
// codepoints it spans. An earlier revision counted every non-URL rune as 1, which
// UNDERCOUNTED CJK and made the pre-create guard a promise the create could not
// keep: docs/api-catalog.md says text over the 280-character cap is rejected before
// anything is created, but 200 Japanese characters (400 to X) passed the guard, the
// campaign and line item were created, and only then did X refuse the tweet — the
// exact avoidable degrade the up-front validation block exists to prevent.
//
// The emoji collapse is not a refinement, it is what keeps the fix from breaking
// the other direction. Weighing an emoji per-codepoint would charge a ZWJ family
// sequence 10 or 12 where X charges 2, and a guard that OVERCOUNTS invents a
// rejection: copy X would have accepted is refused before the create, with no way
// for the operator to tell why. Undercounting only degrades a create that X then
// refuses; overcounting blocks a valid one outright, so the collapse is the arm
// that must be right.
func weightedTweetLen(s string) int {
	// NFC FIRST, exactly as twitter-text does, because X weighs the normalized form and
	// this guard is only worth having if it counts what X counts. A decomposed "é"
	// (U+0065 U+0301) is two runes here and one to X: near the limit that is another
	// OVER-count inventing a rejection of copy X would have accepted. Normalizing is
	// also the conservative direction by construction — NFC composition never lengthens
	// a string in runes — so it can only move this count toward safety.
	//
	// The normalized form is used for COUNTING ONLY. The text published is the caller's
	// own bytes, unchanged: X normalizes on its side, and silently rewriting an
	// operator's copy is not this function's business.
	s = norm.NFC.String(s)

	// URLs next: X rewrites each to a t.co link of fixed weight regardless of the
	// codepoints inside it, so they must not also be weighed rune by rune.
	n := 0
	rest := s
	for _, run := range findTweetURLRuns(s) {
		// The trimmed link is a PREFIX of the matched run, so it still locates at the
		// run's own offset; advancing by its length alone leaves the trailing
		// punctuation in rest, where weightedRunLen charges it as the ordinary
		// character it is rather than burying it inside the fixed t.co weight.
		u := trimTweetURLPunct(run)
		idx := strings.Index(rest, u)
		if idx < 0 {
			// Unreachable: u came from rest's own prefix-ordered matches.
			continue
		}
		n += weightedRunLen(rest[:idx]) + tcoURLWeight
		rest = rest[idx+len(u):]
	}
	return n + weightedRunLen(rest)
}

// runeRange is an inclusive codepoint interval.
type runeRange struct{ lo, hi rune }

// tweetWeightOneRanges are the codepoint ranges X weighs at 1; every codepoint
// outside them weighs 2. These are X's published weighted ranges (the
// `weightedRanges` of twitter-text's v3 configuration, whose weights of 100 against
// a scale of 100 and a defaultWeight of 200 are 1 and 2 here). Latin, digits and
// punctuation fall in the first range; CJK, Hangul, Cyrillic beyond the first range,
// and the emoji planes do not, which is the whole point.
var tweetWeightOneRanges = []runeRange{
	{0x0000, 0x10FF},
	{0x2000, 0x200D},
	{0x2010, 0x201F},
	{0x2032, 0x2037},
}

// emojiPlaneLo/emojiPlaneHi bound the supplementary planes X's emoji set lives in.
// A codepoint at or above emojiPlaneLo starts an emoji presentation sequence on its
// own; a BMP codepoint starts one only when followed by U+FE0F, the variation
// selector that REQUESTS emoji presentation. That split is what keeps a bare "©" or
// "▶" weighed by the range table (X weighs those as text, and "©" as 1) while
// "©️" and "▶️" collapse to 2 like any other emoji.
const (
	emojiPlaneLo = 0x1F000
	emojiPlaneHi = 0x1FFFD
	// zeroWidthJoiner binds the parts of a composed emoji (family, profession).
	zeroWidthJoiner = 0x200D
	// variationSelector16 requests emoji presentation for a BMP codepoint.
	variationSelector16 = 0xFE0F
	// variationSelector15 requests TEXT presentation. It ENDS an emoji cluster rather
	// than joining one — see emojiClusterLen.
	variationSelector15 = 0xFE0E
	// combiningEnclosingKeycap completes a keycap sequence ("1️⃣").
	combiningEnclosingKeycap = 0x20E3
	skinToneLo               = 0x1F3FB
	skinToneHi               = 0x1F3FF
	// regionalIndicatorLo/Hi are the letters a country flag is spelled with: a flag is
	// exactly TWO of them and X weighs the pair as one emoji. They are handled as their
	// own case because a regional indicator is not a modifier of the one before it —
	// left to the joiner rules a flag would be read as two separate emoji and weighed 4.
	regionalIndicatorLo = 0x1F1E6
	regionalIndicatorHi = 0x1F1FF
	// tagLo/tagHi are the tag characters that spell out subdivision flags.
	tagLo = 0xE0020
	tagHi = 0xE007F
)

// weightedRunLen weighs a stretch of text that contains no URL.
func weightedRunLen(s string) int {
	n := 0
	rs := []rune(s)
	for i := 0; i < len(rs); {
		if size := emojiClusterLen(rs[i:]); size > 0 {
			// The whole sequence costs what a single default-weight codepoint costs.
			n += 2
			i += size
			continue
		}
		n += runeWeight(rs[i])
		i++
	}
	return n
}

// runeWeight is X's per-codepoint weight: 1 inside the published weighted ranges,
// 2 outside them.
func runeWeight(r rune) int {
	for _, rr := range tweetWeightOneRanges {
		if r >= rr.lo && r <= rr.hi {
			return 1
		}
	}
	return 2
}

// isRegionalIndicator reports whether r is one of the 26 letters country flags are
// spelled with.
func isRegionalIndicator(r rune) bool {
	return r >= regionalIndicatorLo && r <= regionalIndicatorHi
}

// emojiClusterLen returns how many runes of rs form ONE emoji presentation sequence
// starting at rs[0], or 0 when no such sequence starts there. It is deliberately
// permissive about what it will absorb once a sequence has started — joiners, skin
// tones, variation selectors, keycaps and tag characters — because every one of
// those is a modifier X folds into the single emoji it modifies, and absorbing one
// too many can only move this count DOWN toward the safe direction, never up into
// inventing a rejection.
func emojiClusterLen(rs []rune) int {
	if len(rs) == 0 {
		return 0
	}
	first := rs[0]
	inPlane := first >= emojiPlaneLo && first <= emojiPlaneHi
	// A BMP codepoint is only an emoji when it ASKS to be one — and U+FE0F is not the
	// only way it asks. A skin-tone modifier or an enclosing keycap after a BMP base is
	// itself the request: `✊🏽` is U+270A followed by U+1F3FD with NO variation selector
	// between them, and `1⃣` is a digit followed by U+20E3. Requiring U+FE0F refused to
	// see either sequence and charged 2 per codepoint — 4 for a fist X charges 2 for —
	// which is the OVER-count direction the asymmetry above forbids, because it invents
	// a rejection of copy X would have accepted.
	//
	// Reading a modifier as a request cannot err the other way. A modifier following a
	// base that is not really an emoji is malformed text no operator writes, and folding
	// it into one cluster charges 2 where the per-rune pass charged 3 — still down,
	// still the safe direction.
	requested := len(rs) > 1 && (rs[1] == variationSelector16 ||
		rs[1] == combiningEnclosingKeycap ||
		(rs[1] >= skinToneLo && rs[1] <= skinToneHi))
	if !inPlane && !requested {
		return 0
	}
	// A flag is a PAIR of regional indicators and nothing else; consume exactly two so
	// the pair weighs 2 rather than 2 each, and so a run of four (two flags) is read as
	// two emoji rather than one long one.
	if isRegionalIndicator(first) {
		if len(rs) > 1 && isRegionalIndicator(rs[1]) {
			return 2
		}
		return 1
	}
	i := 1
	for i < len(rs) {
		r := rs[i]
		switch {
		// U+FE0E is absent on purpose, and it is the one selector that must NOT be
		// absorbed. It requests TEXT presentation — it is the codepoint that says "do
		// not render the one before me as an emoji" — so a sequence containing it is
		// not an emoji sequence at all. No RGI emoji sequence contains U+FE0E, and
		// twitter-text's generated data has none, so ending the cluster before it is
		// what twitter-text does rather than a guess about it: `U+1F5A5 U+FE0E` weighs
		// 4 there, and absorbing the selector charged 2. Terminating here needs none of
		// the generated table the round-13 decline was about.
		case r == variationSelector16,
			r == combiningEnclosingKeycap,
			r >= skinToneLo && r <= skinToneHi,
			r >= tagLo && r <= tagHi:
			i++
		case r == zeroWidthJoiner && i+1 < len(rs):
			// The joiner AND the codepoint it joins belong to this one emoji.
			i += 2
		case r == variationSelector15:
			return i
		default:
			return i
		}
	}
	return i
}

// composeTweetText builds the FINAL text of an authored tweet from caller
// copy plus the real destination URL, and validates it before any mutating
// call. The destination URL is appended (space-separated) unless the caller's
// copy already embeds it verbatim, so an authored ad always carries a click
// destination. The composed text must be non-empty and within X's per-Tweet
// character cap, counting the embedded URL at its fixed t.co weight rather
// than its raw length (see weightedTweetLen) — a UTM-decorated registration
// URL is easily 120+ raw runes, and counting it verbatim would reject valid
// copy X would accept.
// textCarriesURL reports whether want appears in text as a LINK IN ITS OWN RIGHT, using
// the same run scanner and punctuation trim that weightedTweetLen counts with.
//
// strings.Contains was the wrong question. A URL is a substring of any URL that carries
// it in a redirect or tracking parameter, so copy containing
// `https://click.example.net/r?next=https://events.lf.org/kc` reads as already having
// the destination — the append is skipped, and X wraps the whole run as the OTHER link.
// The ad then has no direct click destination at all, which is the one thing the append
// exists to guarantee, and it fails silently: the create succeeds and the tweet looks
// fine. Requiring the match to be a whole extracted run is what makes "the text already
// has this link" mean what the caller meant by it.
//
// The runs are trimmed before comparison so `…/kc.` at the end of a sentence still
// counts as the destination, which is the case an operator actually writes.
func textCarriesURL(text, want string) bool {
	if want == "" {
		return true
	}
	for _, run := range findTweetURLRuns(text) {
		if trimTweetURLPunct(run) == want {
			return true
		}
	}
	return false
}

func composeTweetText(callerText, destURL string) (string, error) {
	trimmed := strings.TrimSpace(callerText)
	if trimmed == "" {
		return "", fmt.Errorf("invalid tweet text: must not be empty")
	}
	full := trimmed
	if !textCarriesURL(trimmed, destURL) {
		full = trimmed + " " + destURL
	}
	if n := weightedTweetLen(full); n > maxTweetWeightedChars {
		return "", fmt.Errorf("invalid tweet text: weighted length %d (including the destination URL) exceeds X's %d-character limit", n, maxTweetWeightedChars)
	}
	// The weighted cap counts any URL as 23 regardless of its real length, so it is
	// no bound at all on raw size. See maxTweetRawBytes.
	if n := len(full); n > maxTweetRawBytes {
		return "", fmt.Errorf("invalid tweet text: %d raw bytes (including the destination URL) exceeds the %d-byte request limit; shorten the URL or the copy", n, maxTweetRawBytes)
	}
	return full, nil
}

// composeSingleTweet is the final text of the single authored tweet: in.TweetText composed with
// the promoted-tweet destination. composeVariantTweet is the same for variant i (0-based), whose
// destination carries utm_content=variant-(i+1). buildErr is set when the destination cannot be
// built; err when composeTweetText refuses the text. These are the ONLY places an authored tweet's
// text is composed: CreateCampaign publishes what they return, and CheckComposedTweetTexts (the
// dispatcher's synchronous preflight) refuses what they refuse, so the two cannot diverge.
func composeSingleTweet(in CampaignInput) (text string, buildErr, err error) {
	destURL, buildErr := buildTwitterUTMURL(in)
	if buildErr != nil {
		return "", buildErr, nil
	}
	text, err = composeTweetText(in.TweetText, destURL)
	return text, nil, err
}

func composeVariantTweet(in CampaignInput, i int, copyText string) (text string, buildErr, err error) {
	destURL, buildErr := buildTwitterVariantUTMURL(in, i+1)
	if buildErr != nil {
		return "", buildErr, nil
	}
	text, err = composeTweetText(copyText, destURL)
	return text, nil, err
}

// displayTwitterUtmURL builds a click URL SAFE TO PERSIST in Steps / return to callers:
// it strips any userinfo, fragment, and PRE-EXISTING query params from the registration
// URL (which may carry secrets like ?token=...) and keeps ONLY the generated utm_*
// params. When TweetID/TweetText are both empty (the manual-tweet workflow), this is
// the only UTM URL this client emits, as a template for the operator to compose their
// own tweet around. When TweetText IS set, the real (non-display) counterpart
// buildTwitterUTMURL is embedded directly in the authored tweet's text — this display
// form is still used for the corresponding Steps entry so a query-bearing URL is never
// persisted. Mirrors the reddit client's displayRedditUTMURL.
func displayTwitterUtmURL(in CampaignInput) string {
	u, err := url.Parse(strings.TrimSpace(in.RegistrationURL))
	if err != nil || !u.IsAbs() || u.Hostname() == "" {
		// Never echo a raw/unparseable value with its secrets: reduce to a scheme+host
		// or, failing that, an opaque placeholder.
		if err == nil && u.Scheme != "" && u.Host != "" {
			return u.Scheme + "://" + u.Host
		}
		return "(destination URL redacted)"
	}
	u.User = nil    // drop any basic-auth userinfo
	u.Fragment = "" // a fragment can carry sensitive data; drop it for display
	safe := url.Values{}
	for k, v := range twitterUTMParams(in) {
		safe.Set(k, v)
	}
	u.RawQuery = utm.EncodeQuery(safe, in.HSToken)
	return u.String()
}

// ---------------------------------------------------------------------------
// Public API — campaign creation
// ---------------------------------------------------------------------------

// CampaignInput carries the fields required to create an X Ads campaign.
// Mirrors the TS TwitterCampaignCreateRequest.
//
// TweetID and TweetText are mutually exclusive inputs for Step 4 (the
// promoted-tweet association): a non-empty TweetID always wins — it promotes
// the caller's existing tweet as-is and TweetText, if also set, is ignored (a
// step records that it was ignored). TweetText, when TweetID is empty, makes
// CreateCampaign AUTHOR a NEW tweet via the X Ads API's account-scoped
// "POST accounts/:id/tweet" endpoint and promote it. An authored tweet is
// ALWAYS created with nullcast=true ("Promoted-Only"): it can be attached to
// a Promoted Tweets campaign but does not appear on the public timeline or
// in the poster's followers' feeds. This client never creates an organic
// (nullcast=false) tweet.
type CampaignInput struct {
	EventName       string
	EventSlug       string
	Project         string
	BudgetUsd       float64
	StartDate       string // YYYY-MM-DD
	EndDate         string // YYYY-MM-DD
	TweetID         string
	TweetText       string
	AsUserID        string
	RegistrationURL string
	HSToken         string
	// Image, when non-nil, is attached to the AUTHORED tweet as its media (media.go). It
	// requires TweetText and no TweetID: an existing tweet's media cannot be changed, and
	// silently promoting it without the requested image would spend on a creative nobody
	// approved, so that combination is refused before any request.
	Image *ImageInput
	// MaxBid is the manual starting bid (LFXV2-2665), in the account currency like BudgetUsd.
	// ZERO means AUTOMATIC bidding: the line item is created with bid_strategy AUTO exactly as
	// before. A positive value creates it with bid_strategy MAX, pay_by LINK_CLICK and
	// bid_amount_local_micro — a manual max cost per link click, the shape the bid lever accepts
	// (LineItemBid.ManualCPC). The amount must be a whole number of micro-units, refused rather
	// than rounded, before any request.
	MaxBid float64
	// StageToken, Tactic and SlotToken name a LABELLED or later-slot campaign (multi-campaign
	// cs-4). The dispatcher reads all three from the CLAIMED campaign row (its stored labels and
	// slot version), never from a request, so a retry composes the same name. All empty — every
	// campaign before cs-4, and any unlabelled slot-1 campaign — composes the same name as before
	// (buildTwitterCampaignName):
	//   - StageToken (ToFU, MoFU or BoFU) replaces the fixed "MoFU" in the Funnel Stage segment;
	//   - Tactic (a model.Tactic name token) shapes the Targeting segment (targetingSegment:
	//     "Retargeting" for the retargeting tactic, else "Prospecting <tactic>");
	//   - SlotToken ("#2" from slot 2 on, model.SlotNameToken) is appended to the Targeting
	//     segment too, so a second campaign's name differs from the first's while the name keeps
	//     exactly the 8 segments the data pipeline parses.
	//
	// The composed name is also the key findCampaignByName reuses a campaign by, so a slot-2
	// campaign never finds (and never reuses) slot 1's.
	StageToken string
	Tactic     string
	SlotToken  string
	// EditionYear (a 19xx or 20xx year) is appended to the campaign name's Event segment when the
	// event name names no year (#731, nameedition.EventName), so the 2027 and 2028 editions of an
	// event named without a year never share a name. The dispatcher reads it from the stored brief
	// (briefEditionYear), so a retry composes the same name. Empty, or not a year, adds nothing.
	EditionYear string
	// GeoTargets (ISO 3166-1 alpha-2 country codes) and Languages (X language values) target the
	// line item THIS call creates (#564; create_targeting.go). Both are normalized by
	// NormalizeCreateTargeting and resolved against X's targeting_criteria lookups before anything
	// is created, then sent as LOCATION / LANGUAGE criteria after the line item and before the
	// promoted tweet. Empty means no criterion of that type: the line item serves worldwide / in
	// every language, exactly as before. A REUSED line item that is still PAUSED gets only the
	// requested criteria it does not already hold, before the tweet; one that is not PAUSED, or
	// whose status or criteria cannot be read, stops the create before the tweet. The first
	// country the shared table lists also names the campaign's Region segment (#728,
	// buildTwitterCampaignName).
	GeoTargets []string
	Languages  []string
	// CustomAudienceIDs and ExcludedCustomAudienceIDs (#564 gap 3; custom_audiences.go) are X
	// custom audience ids, sent as CUSTOM_AUDIENCE criteria on the line item: EQ to target, NE to
	// exclude. Checked by ValidateCustomAudienceIDs and confirmed live and targetable on the ad
	// account before anything is created. The exclusions are posted first of all the criteria,
	// and the inclusions last, after the location and language criteria. Empty means no custom
	// audience criterion, as before.
	CustomAudienceIDs         []string
	ExcludedCustomAudienceIDs []string
	// Keywords and InterestIDs (#564 gap 4) add BROAD_KEYWORD and INTEREST criteria (EQ) to the
	// line item, after the languages and before the included custom audiences. They are checked
	// by NormalizeKeywordInterestTargeting; each interest id must be listed by
	// GET targeting_criteria/interests before anything is created. Empty means no criterion of
	// that type, as before.
	Keywords    []string
	InterestIDs []string
	// ConversationTopics (#564 gap 8) add CONVERSATION criteria (EQ) to the line item, after the
	// interests and before the included custom audiences. They are checked by
	// NormalizeConversationTopics; each must be listed by GET targeting_criteria/conversations
	// before anything is created. Empty means no criterion of that type, as before.
	ConversationTopics []string
	// Platforms (#564 gap 9) add PLATFORM criteria (EQ) after the conversation topics. They are
	// checked by NormalizePlatforms; each must be listed by GET targeting_criteria/platforms before
	// anything is created. Empty means no platform criterion: every platform, as before.
	Platforms []string
	// Devices (#564 gap 9) add DEVICE criteria (EQ) after the platforms. They are checked by
	// NormalizeDevices; each must be listed by GET targeting_criteria/devices before anything is
	// created. Empty means no device criterion, as before.
	Devices []string
	// AgeBucket and Gender (#564 gap 9) add one AGE and one GENDER criterion (EQ) after the
	// devices, checked by NormalizeAgeBucket and NormalizeGender (closed sets, no lookup). Empty
	// means no criterion of that type: every age, every gender, as before.
	AgeBucket string
	Gender    string
	// AudienceExpansion (#564 gap 11) is sent as the line item's audience_expansion (BROAD,
	// DEFINED or EXPANDED, checked by NormalizeAudienceExpansion before any request). Empty sends
	// nothing: X applies no expansion, as before. Only a line item THIS call creates carries it; a
	// reused one keeps its own, and a step says so.
	AudienceExpansion string
	// Goal and PrimaryWebEventTag (#564 gap 5; conversion_goal.go) are sent as the line item's goal
	// (WEBSITE_CONVERSIONS) and primary_web_event_tag, checked together by NormalizeConversionGoal
	// before any request. Both empty sends neither: X's default optimization for WEBSITE_CLICKS, as
	// before. Only a line item THIS call creates carries them; a reused one keeps its own, and a
	// step says so. The goal also names the campaign's Objective segment (#731,
	// twitterNameObjective): Conversions for WEBSITE_CONVERSIONS, else Traffic.
	Goal               string
	PrimaryWebEventTag string
	// FollowerLookalikeUserIDs (#564 gap 4c) add SIMILAR_TO_FOLLOWERS_OF_USER criteria (EQ) after
	// the platforms and before the included custom audiences. Checked by
	// NormalizeFollowerLookalikes for shape only: X has no user lookup, so an id X refuses fails at
	// its criterion POST, stopping the create before any tweet with the PAUSED partial retained.
	// Empty means no look-alike criterion, as before.
	FollowerLookalikeUserIDs []string
	// TweetVariants (#564 gap 10; tweet_variants.go) author one nullcast tweet per entry and
	// promote each on the line item, each destination tagged utm_content=variant-N. Checked by
	// NormalizeTweetVariants: 1..MaxTweetVariants non-blank, distinct texts, and never with TweetID
	// or TweetText. Image, when set, is attached to every variant's tweet. Empty means the single
	// tweet path (TweetID / TweetText), as before.
	TweetVariants []string
	// WebsiteCard (#564 gap 6; website_card.go), when non-nil, creates one website card (the
	// creative image or video as its media, Headline as its title, the UTM'd registration URL as its
	// destination) right before the first authoring write, and attaches it by card_uri to every
	// tweet this create authors. It requires Image or Video and an authored tweet (TweetText or
	// TweetVariants, no TweetID). nil means no card, as before.
	WebsiteCard *WebsiteCardInput
	// Video, when non-nil, is attached to the AUTHORED tweet(s) instead of an image (#564 gap 7;
	// video.go): uploaded as amplify_video and added to the Media Library before anything billable
	// exists, then sent as media_keys (or as the website card's media). It requires an authored
	// tweet (TweetText or TweetVariants, no TweetID), excludes Image, and limits the create's
	// targeting criteria to MaxCreateTargetingCriteriaWithVideo.
	Video *VideoInput
}

// manualMaxBidMicros encodes a create-time manual bid in micro-units, refusing (never rounding)
// an amount that is not a whole number of them.
func manualMaxBidMicros(amount float64) (int64, error) {
	if math.IsNaN(amount) || math.IsInf(amount, 0) || amount <= 0 || amount > twitterMaxBid {
		return 0, &bidAmountError{msg: fmt.Sprintf("the manual bid must be a finite number greater than zero and at most %s", strconv.FormatFloat(twitterMaxBid, 'f', -1, 64))}
	}
	micros := toMicroCurrency(amount)
	if float64(micros)/1_000_000 != amount || micros < 1 {
		return 0, &bidAmountError{msg: fmt.Sprintf("the manual bid %s is not a whole number of micro-units; it is refused rather than rounded", strconv.FormatFloat(amount, 'f', -1, 64))}
	}
	return micros, nil
}

// CampaignResult is the outcome of a campaign creation attempt, including a
// step-by-step log. Mirrors the TS TwitterCampaignCreateResult.
type CampaignResult struct {
	Platform     string
	CampaignName string
	CampaignID   string
	// AccountID is the ad account the campaign was CREATED under. The dispatcher's
	// twitterCreationAccountID reads it back so a later read/toggle resolving to a
	// DIFFERENT account is refused rather than addressing the stored campaign id under
	// the wrong account. Marshalled UNTAGGED like the rest of this struct, so the
	// persisted key is the Go field name "AccountID" — the reader matches that.
	//
	// There is NO recoverable fallback: TwitterURL is the bare ads-manager constant and
	// carries no account id, so a row written before this field existed records no
	// provenance and is waved through as "unknown". Only re-dispatch can give it one.
	AccountID    string
	LineItemName string
	LineItemID   string
	// AuthoredTweetID is the id of a NEW promoted-only tweet this call authored
	// (via TweetText), as opposed to an existing tweet the caller supplied via
	// TweetID. Empty when TweetID was used, when no creative input was supplied
	// at all, or when authoring did not confirm an id (see PromotedTweetWarning).
	AuthoredTweetID string
	// MediaKey is the Media Library media_key of the creative image (Image) or video (Video,
	// #564 gap 7) attached to the authored tweet, recorded so the persisted result names the
	// library entry a later dispatch of the same bytes reuses. Empty when neither was requested.
	MediaKey        string
	PromotedTweetID string
	// PromotedTweets records every variant's outcome (#564 gap 10), in variant order, including
	// a tweet published whose promotion was not confirmed. Empty on the single-tweet path, whose
	// outcome is AuthoredTweetID / PromotedTweetID alone. On the variant path PromotedTweetID and
	// AuthoredTweetID repeat the FIRST promoted / authored entry, so a reader of the single fields
	// still sees a tweet when one exists. Set on partial results too: a published tweet is the one
	// artifact a retry does not reuse.
	PromotedTweets []PromotedTweetResult `json:",omitempty"`
	// CardURI is the website card (#564 gap 6) this create made and attached to its authored
	// tweet(s); empty when no card was requested or none was confirmed.
	CardURI string `json:",omitempty"`
	// PromotedTweetWarning is non-empty when the promoted-tweet association could
	// not be confirmed (POST failed, or returned a malformed/empty response). The
	// campaign and line item may still have been created, so the overall call is
	// not fatal, but consumers MUST NOT treat a result with this set as an
	// unqualified success. The warning distinguishes two cases the consumer MUST
	// respect: a DEFINITE failure (a 4xx rejection / pre-send error — the message
	// says the promoted tweet must be "added manually", safe to do) versus an
	// UNCONFIRMED outcome (an ambiguous 3xx/5xx/transport failure, or a 2xx with no
	// id — the message says "verify ... before retrying"). For an UNCONFIRMED
	// result the association MAY already exist, so the consumer must VERIFY in X Ads
	// Manager before adding or retrying — adding manually then would create the
	// duplicate this signal exists to prevent. Read the warning text; do not assume
	// manual addition is always safe.
	PromotedTweetWarning string
	// Reused is true when this call REUSED an existing campaign and/or line item by
	// name instead of creating fresh ones, and therefore did NOT apply this request's
	// budget/config/flight-dates to it (find-or-create is idempotent by name; an
	// authoritative reconcile is the orchestrator's job, LFXV2-2665). The details are
	// in Steps. Consumers MUST NOT treat a reused result as an unqualified success:
	// the campaign may be serving under a DIFFERENT budget/config, or an existing line
	// item may already be ENABLED under different dates than this request expects.
	Reused bool
	// BidApplied reports that THIS run created the line item, which carries the bid strategy,
	// charge unit and bid (LFXV2-2665). A reused line item keeps its existing bidding, so the
	// dispatcher records the strategy and starting bid only when this is true. Set only on the
	// successful result.
	BidApplied bool
	TwitterURL string
	Steps      []string
}

var dateRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

// accountIDRe restricts an X Ads account_id / funding_instrument_id to a safe
// charset. These ids interpolate directly into the account-scoped request path
// (accountURL) and into query params, so a value containing a path/query/
// fragment delimiter ('/', '?', '#') or whitespace/control chars could redirect
// a campaign/list POST to a DIFFERENT account-scoped path (path injection) or
// corrupt the funding param. Real X Ads ids are alphanumeric handles (e.g.
// "18ce54d4x5t"), so restrict to letters and digits — the tightest charset that
// still accepts every real id — and validate up front, before any mutating call.
var accountIDRe = regexp.MustCompile(`^[A-Za-z0-9]+$`)

// tweetIDRe matches an X Tweet id: a positive decimal snowflake of 1–19 digits
// with no leading zero. A malformed value ("not-a-tweet", "0", or an
// arbitrarily long decimal that can't be a real snowflake) would otherwise reach
// the promoted_tweets POST and be rejected AFTER the campaign and line item are
// already created, leaving a partial/orphaned campaign — so the format is
// validated up front, before any mutating call. (Snowflakes are positive int64s,
// so at most 19 digits; "0" and leading-zero forms are not valid ids.)
var tweetIDRe = regexp.MustCompile(`^[1-9][0-9]{0,18}$`)

// validateDate enforces both the YYYY-MM-DD shape and that the value is a real
// calendar date. The regex alone accepts impossible dates like "2026-99-99",
// which would be forwarded as a bogus ISO8601 timestamp to the X Ads API; a
// strict time.Parse (which rejects out-of-range months/days) closes that gap
// before any mutating call. label is "start" or "end" for the error message.
func validateDate(label, date string) error {
	if !dateRe.MatchString(date) {
		return fmt.Errorf("invalid %s date format: %s — expected YYYY-MM-DD", label, domain.CallerValue(date))
	}
	if _, err := time.Parse("2006-01-02", date); err != nil {
		return fmt.Errorf("invalid %s date: %s is not a real calendar date", label, domain.CallerValue(date))
	}
	return nil
}

// CreateCampaign runs the campaign -> line_item -> promoted_tweet creation
// flow, reusing existing entities by name for idempotency. It mirrors
// executeTwitterCampaignCreation in the TS. The campaign and line item are
// created PAUSED (entity_status=PAUSED); the promoted-tweet association is
// created ACTIVE by the API (the endpoint does not accept entity_status), but
// the paused line item gates delivery so nothing serves until it is enabled.
//
// IMPORTANT — non-standard error contract: on an AMBIGUOUS or partial failure this
// returns a NON-NIL *CampaignResult ALONGSIDE a non-nil error. The result carries
// whatever was (or may have been) created — the deterministic CampaignName, and
// CampaignID/LineItemID once known — so the caller can reconcile the possibly-
// orphaned resources by name/id before retrying (a blind retry would duplicate
// them). Callers MUST inspect the returned result when err != nil, not discard it.
// (nil, err) is returned only up to and including the initial campaign create,
// when nothing has (or may have) been created — a validation/pre-send error, a
// name-lookup failure, or a definite 4xx/429 POST rejection. Once the campaign is
// created/reused or its create is ambiguous, a non-nil partial is always returned.
func (c *Client) CreateCampaign(ctx context.Context, in CampaignInput) (*CampaignResult, error) {
	steps := []string{}

	// Validate EventName before any mutating call: an empty/whitespace value
	// would produce identical generic campaign & line-item names for every such
	// request, letting the find-by-name lookup silently reuse an unrelated
	// campaign. Trim and normalize it up front so every downstream builder sees
	// the cleaned value.
	in.EventName = strings.TrimSpace(in.EventName)
	if in.EventName == "" {
		return nil, domain.PreflightRefusalf("invalid event name: must not be empty")
	}
	if utf8.RuneCountInString(in.EventName) > maxEventNameLen {
		return nil, domain.PreflightRefusalf("invalid event name: exceeds %d characters", maxEventNameLen)
	}

	// Validate Project before any mutating call. The Project segment of the
	// composed campaign name is the attribution key the data pipeline joins on, so
	// it must be the authenticated caller-supplied canonical slug. Defaulting an
	// omitted Project to a hardcoded slug (e.g. "tlf") would misattribute a
	// non-TLF campaign, so reject an empty/whitespace value outright. Trim and
	// store the cleaned value so every downstream builder sees the same input.
	in.Project = strings.TrimSpace(in.Project)
	if in.Project == "" {
		return nil, domain.PreflightRefusalf("invalid project: must not be empty")
	}

	// Validate budget. Reject NaN/Inf/non-positive, reject values above the
	// int64 micro-unit overflow cap, and reject anything that rounds to zero (or
	// negative) micro-units — such a value passes a naive >0 check but would send
	// a zero/negative daily_budget_amount_local_micro.
	if math.IsNaN(in.BudgetUsd) || math.IsInf(in.BudgetUsd, 0) || in.BudgetUsd <= 0 {
		return nil, domain.PreflightRefusalf("invalid budget: must be a positive number")
	}
	if in.BudgetUsd > maxBudgetUsd {
		return nil, domain.PreflightRefusalf("invalid budget: must be at most %v", maxBudgetUsd)
	}
	if toMicroCurrency(in.BudgetUsd) <= 0 {
		return nil, domain.PreflightRefusalf("invalid budget: %g rounds to zero micro-units", in.BudgetUsd)
	}
	var maxBidMicros int64
	if in.MaxBid != 0 {
		micros, err := manualMaxBidMicros(in.MaxBid)
		if err != nil {
			// Service-authored, numeric-only, raised before verifyAccount: operator-safe (issue #208).
			return nil, domain.WrapPreflightRefusal(err)
		}
		// X: a line item's bid_amount_local_micro "should not exceed daily_budget_amount_local_micro
		// or total_budget_amount_local_micro of the parent campaign" (Campaign Management reference,
		// line items) — the rule UpdateLineItemBid reports as an amount refusal. Checked HERE, in
		// the same micro-units the campaign's daily_budget_amount_local_micro is sent in, so a bid
		// over the budget is refused before the campaign POST rather than by the line-item POST
		// after the paid campaign exists (PR #332 review).
		if micros > toMicroCurrency(in.BudgetUsd) {
			return nil, domain.WrapPreflightRefusal(&bidAmountError{msg: fmt.Sprintf("the manual bid %s exceeds the campaign's daily budget %s; X does not accept a line item bid above its campaign's budget",
				strconv.FormatFloat(in.MaxBid, 'f', -1, 64), strconv.FormatFloat(in.BudgetUsd, 'f', -1, 64))})
		}
		maxBidMicros = micros
	}
	// validateDate and validateImageInput (below) are pure, service-authored checks that
	// render caller values through domain.CallerValue, so their refusals are operator-safe.
	if err := validateDate("start", in.StartDate); err != nil {
		return nil, domain.WrapPreflightRefusal(err)
	}
	if err := validateDate("end", in.EndDate); err != nil {
		return nil, domain.WrapPreflightRefusal(err)
	}
	if in.EndDate <= in.StartDate {
		return nil, domain.PreflightRefusalf("end date %s must be after start date %s", domain.CallerValue(in.EndDate), domain.CallerValue(in.StartDate))
	}
	// X requires a line-item start_time in the FUTURE. A past start is only caught at the
	// line-item POST, AFTER the campaign is already created — leaving a retained orphan.
	// Reject it here, before any mutating call. The date is sent to X as UTC midnight
	// (toIso8601Utc → "<date>T00:00:00Z"), so compare THAT effective start instant
	// against now PLUS a lead-time buffer: the line-item POST runs after several other
	// requests (up to providerCallTimeout), so a start only moments ahead could be past
	// by the time it's submitted (e.g. a create started just before UTC midnight crossing
	// into the next day). Requiring minStartLead of headroom keeps the start in the future
	// through the whole create flow.
	if start, perr := time.Parse(time.RFC3339, toIso8601Utc(in.StartDate)); perr == nil {
		if !start.After(c.timeFn().UTC().Add(minStartLead)) {
			return nil, domain.PreflightRefusalf("start date %s is too soon (X requires a start_time in the future; it must be at least %s ahead of now to survive the create flow; the date is sent as %s)", domain.CallerValue(in.StartDate), minStartLead, domain.CallerValue(toIso8601Utc(in.StartDate)))
		}
	}

	// Validate the registration URL up front, before any mutating call. In the
	// manual-tweet workflow (TweetID omitted) it is the only ad destination and is
	// fed into displayTwitterUtmURL, which would otherwise accept an empty/relative/
	// non-http value and emit a corrupt destination. Require a valid absolute
	// http/https URL with a real host always, mirroring the reddit/linkedin clients.
	if err := validateRegistrationURL(in.RegistrationURL); err != nil {
		return nil, err
	}

	// Validate the tweet id FORMAT up front, before any mutating call. A blank
	// TweetID is optional (it skips the promoted-tweet step below), so only a
	// supplied value is checked. X Tweet ids are decimal snowflake ids; a
	// non-numeric value ("not-a-tweet") would otherwise reach the promoted_tweets
	// POST and be rejected only AFTER the campaign and line item are created,
	// leaving a partial campaign. Trim and store the cleaned value so the same
	// value is validated here and sent in Step 4.
	in.TweetID = strings.TrimSpace(in.TweetID)
	if in.TweetID != "" {
		if !tweetIDRe.MatchString(in.TweetID) {
			return nil, domain.PreflightRefusalf("invalid tweet id: %s must be a numeric X Tweet id", domain.CallerValue(in.TweetID))
		}
		// The 1–19 digit shape still admits values above the max positive int64
		// snowflake (e.g. 9999999999999999999); parse to reject those before any
		// mutating call rather than letting X reject tweet_ids after the campaign
		// and line item exist.
		if _, perr := strconv.ParseInt(in.TweetID, 10, 64); perr != nil {
			return nil, domain.PreflightRefusalf("invalid tweet id: %s is out of range for an X Tweet id", domain.CallerValue(in.TweetID))
		}
	}

	// TweetText authors a NEW tweet in Step 4 and is only USED when TweetID is
	// empty (an explicit TweetID always wins — see CampaignInput's doc). Only
	// validate it when it will actually be used: if both are supplied, the text
	// is ignored (a step records that), so a malformed-but-unused TweetText must
	// not fail an otherwise-valid campaign. composedTweetText is precomputed here
	// (before any mutating call) so Step 4 need not re-validate.
	var composedTweetText string
	if in.TweetID == "" && strings.TrimSpace(in.TweetText) != "" {
		text, buildErr, err := composeSingleTweet(in)
		if buildErr != nil {
			return nil, buildErr
		}
		if err != nil {
			// Fixed text and counts only (never the URL or the copy): operator-safe.
			return nil, domain.WrapPreflightRefusal(err)
		}
		// This is the one workflow that publishes URLs verbatim — the registration
		// URL's pre-existing query AND any link the caller put in their own copy.
		// Screen the COMPOSED text, so what is checked is exactly what is published,
		// and do it here, before the campaign and line item exist, so the refusal
		// costs nothing to recover from.
		if err := rejectCredentialQueryParamsInText(text); err != nil {
			return nil, err
		}
		composedTweetText = text
	}
	// Tweet variants (#564 gap 10): each composed with its own utm_content and screened exactly as
	// the single tweetText is, before any request.
	variantTexts, verr := NormalizeTweetVariants(in.TweetVariants, in.TweetID, in.TweetText)
	if verr != nil {
		return nil, domain.PreflightRefusalf("invalid twitterConfig.%s", verr.Error())
	}
	composedVariants := make([]string, 0, len(variantTexts))
	for i, t := range variantTexts {
		text, buildErr, err := composeVariantTweet(in, i, t)
		if buildErr != nil {
			return nil, buildErr
		}
		if err != nil {
			return nil, domain.PreflightRefusalf("invalid twitterConfig.%s: variant %d: %s", FieldTweetVariants, i+1, err.Error())
		}
		if err := rejectCredentialQueryParamsInText(text); err != nil {
			return nil, err
		}
		composedVariants = append(composedVariants, text)
	}
	// A creative image rides on the AUTHORED tweet only. Refused here, before any request, when
	// no tweet will be authored — an explicit TweetID wins over TweetText, and an existing
	// tweet's media cannot be changed — rather than dropped, because the campaign would then
	// serve without the image the caller asked for.
	// A creative video (#564 gap 7), the same way; an image and a video are never both attached.
	if in.Video != nil {
		if in.Image != nil {
			return nil, domain.PreflightRefusalf("invalid creative video: a tweet carries an image or a video, not both; omit imageAssetId or videoAssetId")
		}
		if composedTweetText == "" && len(composedVariants) == 0 {
			return nil, domain.PreflightRefusalf("invalid creative video: a video is attached only to an authored tweet, so it requires tweetText (or variants) and no tweetId")
		}
		if err := validateVideoInput(in.Video); err != nil {
			return nil, domain.WrapPreflightRefusal(err)
		}
	}
	if in.Image != nil {
		if composedTweetText == "" && len(composedVariants) == 0 {
			return nil, domain.PreflightRefusalf("invalid creative image: an image is attached only to an authored tweet, so it requires tweetText (or variants) and no tweetId")
		}
		if err := validateImageInput(in.Image); err != nil {
			return nil, domain.WrapPreflightRefusal(err)
		}
	}

	// Website card (#564 gap 6): a closed rule set, checked before any request. The card's media is
	// the creative image or video, and it rides on an authored tweet only.
	var cardHeadline, cardDestURL string
	if in.WebsiteCard != nil {
		h, herr := NormalizeWebsiteCardHeadline(in.WebsiteCard.Headline)
		if herr != nil {
			return nil, domain.PreflightRefusalf("invalid twitterConfig.%s", herr.Error())
		}
		if composedTweetText == "" && len(composedVariants) == 0 {
			return nil, domain.PreflightRefusalf("invalid twitterConfig.%s: a website card rides on an authored tweet, so it requires tweetText (or variants) and no tweetId", FieldWebsiteCard)
		}
		if in.Image == nil && in.Video == nil {
			return nil, domain.PreflightRefusalf("invalid twitterConfig.%s: a website card needs media, so it requires imageAssetId or videoAssetId", FieldWebsiteCard)
		}
		dest, derr := buildTwitterCardUTMURL(in)
		if derr != nil {
			return nil, derr
		}
		if err := rejectCredentialQueryParams(dest); err != nil {
			return nil, err
		}
		cardHeadline, cardDestURL = h, dest
	}

	// Create-time targeting (#564): the pure rules first, here, with the other caller checks;
	// X's lookups run below, once the account config is known to be usable.
	geoTargets, languages, terr := NormalizeCreateTargeting(in.GeoTargets, in.Languages)
	if terr != nil {
		// Fixed text plus CallerValue-rendered entries: operator-safe.
		return nil, domain.PreflightRefusalf("invalid twitterConfig.%s", terr.Error())
	}
	// Custom audiences (#564 gap 3): the id rules here; the live check runs below with the lookups.
	if aerr := ValidateCustomAudienceIDs(in.CustomAudienceIDs, in.ExcludedCustomAudienceIDs); aerr != nil {
		// Fixed text naming the list and a position, never a value: operator-safe.
		return nil, domain.PreflightRefusalf("invalid twitterConfig.%s", aerr.Error())
	}
	// Keywords and interests (#564 gap 4), the same way.
	keywords, interestIDs, kerr := NormalizeKeywordInterestTargeting(in.Keywords, in.InterestIDs)
	if kerr != nil {
		return nil, domain.PreflightRefusalf("invalid twitterConfig.%s", kerr.Error())
	}
	// Conversation topics (#564 gap 8), the same way.
	topics, oerr := NormalizeConversationTopics(in.ConversationTopics)
	if oerr != nil {
		return nil, domain.PreflightRefusalf("invalid twitterConfig.%s", oerr.Error())
	}
	// Audience expansion (#564 gap 11): a closed set, checked before any request.
	audienceExpansion, xerr := NormalizeAudienceExpansion(in.AudienceExpansion)
	if xerr != nil {
		return nil, domain.PreflightRefusalf("invalid twitterConfig.%s", xerr.Error())
	}
	// Conversion goal and web event tag (#564 gap 5), the same way.
	goal, webEventTag, cgerr := NormalizeConversionGoal(in.Goal, in.PrimaryWebEventTag)
	if cgerr != nil {
		return nil, domain.PreflightRefusalf("invalid twitterConfig.%s", cgerr.Error())
	}
	// Platforms (#564 gap 9), the same way.
	platforms, perr := NormalizePlatforms(in.Platforms)
	if perr != nil {
		return nil, domain.PreflightRefusalf("invalid twitterConfig.%s", perr.Error())
	}
	// Devices, age and gender (#564 gap 9), the same way.
	devices, derr := NormalizeDevices(in.Devices)
	if derr != nil {
		return nil, domain.PreflightRefusalf("invalid twitterConfig.%s", derr.Error())
	}
	ageBucket, aerr := NormalizeAgeBucket(in.AgeBucket)
	if aerr != nil {
		return nil, domain.PreflightRefusalf("invalid twitterConfig.%s", aerr.Error())
	}
	gender, gerr := NormalizeGender(in.Gender)
	if gerr != nil {
		return nil, domain.PreflightRefusalf("invalid twitterConfig.%s", gerr.Error())
	}
	// Follower look-alikes (#564 gap 4c): shape only; X has no user lookup.
	lookalikes, lerr := NormalizeFollowerLookalikes(in.FollowerLookalikeUserIDs)
	if lerr != nil {
		return nil, domain.PreflightRefusalf("invalid twitterConfig.%s", lerr.Error())
	}
	// And all the criteria together must fit the paced-write budget (MaxCreateTargetingCriteria).
	nCriteria := len(geoTargets) + len(languages) + len(keywords) + len(interestIDs) + len(topics) + len(platforms) + len(devices) + countSet(ageBucket) + countSet(gender) + len(lookalikes) + len(in.CustomAudienceIDs) + len(in.ExcludedCustomAudienceIDs)
	if cerr := CheckCreateCriteriaCount(nCriteria); cerr != nil {
		// Fixed text and counts only: operator-safe.
		return nil, domain.PreflightRefusalf("invalid twitterConfig: %s", cerr.Error())
	}
	// A video's upload and processing need room in the same budget (#564 gap 7).
	if in.Video != nil {
		if cerr := CheckCreateCriteriaCountWithVideo(nCriteria); cerr != nil {
			return nil, domain.PreflightRefusalf("invalid twitterConfig: %s", cerr.Error())
		}
	}

	// Validate required account config before any mutating call. account_id and
	// funding_instrument_id are both required by the X Ads campaign-create
	// contract, but a stored connection may persist them as empty (or
	// whitespace-only) strings (the connection contract permits
	// funding_instrument_id to be omitted). NewClient already trimmed both, so a
	// padded " acc1 " is now stored — and thus validated AND sent — as "acc1";
	// checking the stored (trimmed) value here means a whitespace-only input is
	// rejected outright rather than corrupting the account path / funding param.
	if c.account.AccountID == "" {
		return nil, domain.PreflightRefusalf("invalid account config: account_id must not be empty")
	}
	if !accountIDRe.MatchString(c.account.AccountID) {
		// A non-empty check is not enough: account_id is interpolated into the
		// account-scoped request path (accountURL), so a value with '/', '?', '#',
		// or whitespace/control chars could redirect this POST to a different
		// account path. Reject anything outside the safe alphanumeric charset.
		return nil, domain.PreflightRefusalf("invalid account config: account_id %s must contain only letters and digits", domain.CallerValue(c.account.AccountID))
	}
	if c.account.FundingInstrumentID == "" {
		return nil, domain.PreflightRefusalf("invalid account config: funding_instrument_id must not be empty")
	}
	if !accountIDRe.MatchString(c.account.FundingInstrumentID) {
		return nil, domain.PreflightRefusalf("invalid account config: funding_instrument_id %s must contain only letters and digits", domain.CallerValue(c.account.FundingInstrumentID))
	}

	// Compose and validate the entity names before ANY network call: even with
	// EventName and Project individually bounded, the composed campaign / line-item
	// names can exceed X's 255-rune entity-name limit, so reject an oversized name
	// up front rather than after a wasted account-verify / lookup round trip.
	campaignName := buildTwitterCampaignName(in)
	// Fixed labels and counts only, raised before verifyAccount (the first request), so
	// operator-safe (issue #208): a 200-rune event name passes its own bound and can still
	// overflow the composed name.
	if err := validateEntityName("campaign", campaignName); err != nil {
		return nil, domain.WrapPreflightRefusal(err)
	}
	// The last segment names the line item's bid strategy (LFXV2-2665): AUTO for automatic, MAX
	// for a manual bid. A manual line item named AUTO would misstate its bidding, and the two
	// strategies sharing a name would let a retry of one reuse the other's line item.
	lineItemBid := "AUTO"
	if in.MaxBid != 0 {
		lineItemBid = BidStrategyMax
	}
	lineItemName := fmt.Sprintf("Events | %s | Promoted Tweets | %s", strings.ReplaceAll(in.EventName, "|", "-"), lineItemBid)
	if err := validateEntityName("line item", lineItemName); err != nil {
		return nil, domain.WrapPreflightRefusal(err)
	}

	// Step 1: verify account (non-fatal).
	c.verifyAccount(ctx, &steps)

	// Step 1a: resolve the create-time targeting against X's lookups (reads). A value X does not
	// offer, or a lookup that could not be read, stops the create HERE, with nothing created.
	criteria, err := c.resolveCreateTargeting(ctx, geoTargets, languages, keywords, interestIDs, topics, platforms, devices, ageBucket, gender)
	if err != nil {
		return nil, err
	}
	// The follower look-alikes (#564 gap 4c) follow the platforms, devices, age and gender. Nothing is looked up: an id X
	// refuses fails at its criterion POST in Step 3b, which stops before any tweet.
	criteria = append(criteria, followerLookalikeCriteria(lookalikes)...)
	// Step 1a': the custom audiences (#564 gap 3) must each be live and targetable on this ad
	// account, also before anything is created. Exclusions go first among all the criteria, so a
	// create that stops part-way has applied the suppression before any inclusion.
	if len(in.CustomAudienceIDs) > 0 || len(in.ExcludedCustomAudienceIDs) > 0 {
		if err := c.checkCustomAudiences(ctx, in.CustomAudienceIDs, in.ExcludedCustomAudienceIDs); err != nil {
			return nil, err
		}
		excluded, included := customAudienceCriteria(in.CustomAudienceIDs, in.ExcludedCustomAudienceIDs)
		criteria = append(append(excluded, criteria...), included...)
	}

	// Step 1b: the creative image, BEFORE anything billable exists (media.go). A failure here
	// is (nil, err): no campaign, line item or tweet has been created, and a library entry this
	// call managed to add is found by name on the retry rather than added twice.
	var mediaKey string
	if in.Image != nil {
		key, err := c.ensureImageMedia(ctx, in.Image, &steps)
		if err != nil {
			return nil, err
		}
		mediaKey = key
	}
	// Step 1b': the creative video (#564 gap 7), the same way and with the same (nil, err) contract:
	// uploaded as amplify_video and processed (bounded) before the campaign POST.
	if in.Video != nil {
		key, err := c.ensureMedia(ctx, in.Video.Bytes, in.Video.MIME, videoMedia, &steps)
		if err != nil {
			return nil, err
		}
		mediaKey = key
	}

	// Step 2: create campaign (PAUSED), reusing by name.
	campaignID, err := c.findCampaignByName(ctx, campaignName)
	if err != nil {
		return nil, err
	}
	// A campaign created before #731 carries no edition year and Awareness in the Objective
	// segment, one created before #728 also Global in the Region segment, and one created before
	// #587 also the legacy Targeting segment (the tactic appended to "Prospecting"). When the
	// current name finds nothing, look those names up too, newest first, and keep using the first
	// that exists, so a retry spanning any of those changes reuses that campaign instead of
	// creating a second one. Nothing has been created yet, so a failed lookup is a plain (nil, err).
	if campaignID == "" {
		for _, earlier := range twitterCampaignNameFallbacks(in, campaignName) {
			found, err := c.findCampaignByName(ctx, earlier)
			if err != nil {
				return nil, err
			}
			if found != "" {
				campaignID, campaignName = found, earlier
				break
			}
		}
	}
	// Track whether the campaign was created by THIS call or reused from a prior
	// one, so downstream partial-failure messages don't claim "created" for a
	// resource this call merely found.
	campaignReused := campaignID != ""
	if campaignID != "" {
		// Find-or-create is idempotent by name, but a reused campaign may have been
		// created with a DIFFERENT budget/config than THIS request carries (e.g. a
		// re-dispatch with a corrected BudgetUsd). We deliberately do NOT update the
		// campaign here — that is a separate PUT endpoint and an authoritative
		// reconcile is the orchestrator's job (LFXV2-2665). Surface the divergence as
		// a warning step (mirroring the promoted-tweet warning pattern) so an operator
		// can see the existing config was NOT changed to match this request.
		steps = append(steps, fmt.Sprintf("Reusing existing campaign: %s", campaignID))
		steps = append(steps, fmt.Sprintf("Warning: reused existing campaign %s by name; its budget/config were NOT updated to match this request (%.2f/day in the account currency) — verify/reconcile in X Ads Manager", campaignID, in.BudgetUsd))
	} else {
		// X Ads v12 create endpoints take parameters as URL query params (not a
		// JSON body), and use entity_status=PAUSED (not paused=true). Note: the
		// campaign endpoint does NOT accept start_time/end_time in v12 — flight
		// dates belong on the line item (sent below); including them here gets the
		// campaign create rejected.
		campaignParams := map[string]string{
			"name":                            campaignName,
			"funding_instrument_id":           c.account.FundingInstrumentID,
			"daily_budget_amount_local_micro": strconv.FormatInt(toMicroCurrency(in.BudgetUsd), 10),
			"entity_status":                   "PAUSED",
		}
		// pace bounds writes on the CLIENT, so this covers both this dispatch's own
		// sequential writes (campaign -> line item -> promoted tweet) AND concurrent
		// dispatches sharing the instance handed out by the dispatch client cache.
		// It does NOT span replicas: separate pods can still POST at the same
		// instant, which needs cross-replica coordination tracked by LFXV2-2665
		// (durable dispatch). The 429 exponential-backoff retry in doRequestAbs
		// remains the backstop if the account limit is hit anyway. See pace.
		if err := c.pace(ctx); err != nil {
			return nil, err
		}
		// campaignNamePartial builds a result carrying only the deterministic campaign
		// NAME (no id yet) so an ambiguous/malformed campaign create is reconcilable by
		// name rather than discarded — mirrors the meta/reddit clients' name-only
		// partial for the first create step (the partialResult helper below needs the
		// campaignID, which we don't have here).
		campaignNamePartial := func() *CampaignResult {
			return &CampaignResult{
				Platform:     "twitter-ads",
				CampaignName: campaignName,
				AccountID:    c.account.AccountID,
				MediaKey:     mediaKey,
				TwitterURL:   AdsManagerURL,
				Steps:        steps,
			}
		}
		resp, err := c.createRequest(ctx, "campaigns", campaignParams, false /* NOT retry-safe: the by-name lookup is above the retry loop, not inside it */)
		if err != nil {
			// An AMBIGUOUS failure (mutating 3xx/5xx or a transport error) may follow a
			// committed campaign create — X may have made the PAUSED campaign under the
			// deterministic name. Return a name-carrying partial + UNCONFIRMED so a
			// caller verifies before retrying rather than blind-creating a duplicate. A
			// definite 4xx/pre-send error means nothing was created: plain (nil, err).
			// Mirrors the line-item/promoted-tweet paths and the meta/reddit clients.
			if createOutcomeAmbiguous(err) {
				return campaignNamePartial(), fmt.Errorf("x campaign creation UNCONFIRMED (a PAUSED campaign %q may exist — verify in X Ads Manager before retrying): %w", campaignName, err)
			}
			return nil, err
		}
		campaignID = extractID(resp)
		if campaignID == "" {
			// A 2xx with no id is a malformed SUCCESS: X may have created the PAUSED
			// campaign but didn't return a usable id. Reconcilable by name + UNCONFIRMED,
			// not a bare failure.
			return campaignNamePartial(), fmt.Errorf("x campaign creation UNCONFIRMED (X returned a 2xx with no campaign ID; a PAUSED campaign %q may exist — verify in X Ads Manager before retrying)", campaignName)
		}
		steps = append(steps, fmt.Sprintf("Campaign created: %s (PAUSED, %.2f/day in the account currency)", campaignID, in.BudgetUsd))
	}

	// partialResult builds a *CampaignResult carrying the already-created (PAUSED)
	// campaign — and, once known, the line item — plus the steps completed so far.
	// It is returned ALONGSIDE the error at every downstream failure point after the
	// campaign POST already succeeded, so an orphaned paid resource is identifiable
	// for cleanup/reconcile and a caller retry can reconcile it instead of blindly
	// creating a duplicate. This only makes the orphan IDENTIFIABLE — it does not
	// resume creation. True retry-safe idempotency (not re-creating the campaign /
	// line item on retry) needs provider idempotency keys / the orchestrator claim,
	// tracked in LFXV2-2665. Mirrors the meta/reddit clients' partial-result helper.
	// lineItemID is captured by reference so the returned result includes it once
	// Step 3 has created it. authoredTweetID is captured for the same reason and is
	// the most load-bearing of the three: a published tweet is the only IRREVERSIBLE
	// artifact this flow creates — a PAUSED campaign and line item are reused by name
	// on a retry, but a tweet is not, and it sits under the LF handle until someone
	// deletes it. Declaring it below this closure (as it originally was) meant an
	// abort between authoring and promotion persisted AuthoredTweetID: "" for a tweet
	// that provably exists, leaving the prose Steps entry as its only trace.
	var lineItemID string
	var lineItemReused bool
	var authoredTweetID string
	// promotedTweetID is captured for the same reason: on the variant path an abort after a
	// confirmed promotion must still name it in the single PromotedTweetID field.
	var promotedTweetID string
	// promotedTweets is the variant path's per-variant record (#564 gap 10), captured by the
	// closure for the same reason as authoredTweetID: it names every tweet already published.
	var promotedTweets []PromotedTweetResult
	// cardURI is the website card (#564 gap 6) once created (ensureCard below).
	var cardURI string
	partialResult := func() *CampaignResult {
		return &CampaignResult{
			Platform:        "twitter-ads",
			CampaignName:    campaignName,
			CampaignID:      campaignID,
			LineItemName:    lineItemName,
			LineItemID:      lineItemID,
			AuthoredTweetID: authoredTweetID,
			PromotedTweetID: promotedTweetID,
			PromotedTweets:  append([]PromotedTweetResult(nil), promotedTweets...),
			MediaKey:        mediaKey,
			CardURI:         cardURI,
			// Reused must be set on partial results too, not just the final success —
			// a downstream error AFTER a campaign/line-item reuse still carries the
			// config-drift signal (the closure reads the current campaignReused/
			// lineItemReused by reference, so a line-item reuse set below is reflected).
			Reused:     campaignReused || lineItemReused,
			AccountID:  c.account.AccountID,
			TwitterURL: AdsManagerURL,
			Steps:      steps,
		}
	}
	// campaignStatus / lineItemStatus describe, in partial-failure error messages,
	// whether the resource that already exists was CREATED by this call or REUSED
	// (found by name). Wording a reused resource as "created" is misleading during
	// cleanup/reconcile, so the message reflects the actual provenance.
	// ensureCard creates the website card (#564 gap 6) and returns its card_uri; nil
	// when no card was requested. Called only once a tweet is about to be authored, so a create that
	// authors nothing creates no card.
	var ensureCard func() (string, error)
	if in.WebsiteCard != nil {
		// Called at most once per create: by the single-tweet path or, before its loop, by
		// promoteTweetVariants.
		ensureCard = func() (string, error) {
			uri, err := c.createWebsiteCard(ctx, websiteCardName(campaignName), cardHeadline, mediaKey, cardDestURL)
			if err != nil {
				return "", err
			}
			cardURI = uri
			steps = append(steps, fmt.Sprintf("Website card created: %s (attached to the authored tweet by card_uri)", uri))
			return uri, nil
		}
	}
	campaignStatus := func() string {
		if campaignReused {
			return fmt.Sprintf("campaign %s reused, PRE-EXISTING", campaignID)
		}
		return fmt.Sprintf("campaign %s created, PAUSED", campaignID)
	}
	lineItemStatus := func() string {
		if lineItemReused {
			return fmt.Sprintf("line item %s reused, PRE-EXISTING", lineItemID)
		}
		return fmt.Sprintf("line item %s created, PAUSED", lineItemID)
	}

	// Step 3: create line item (ad group), reusing by name.
	lineItemID, err = c.findLineItemByName(ctx, campaignID, lineItemName)
	if err != nil {
		return partialResult(), fmt.Errorf("x line item lookup failed (%s): %w", campaignStatus(), err)
	}
	if lineItemID != "" {
		lineItemReused = true
		// A same-name line item is reused without re-checking its entity_status or
		// flight dates. If it was previously ENABLED, the promoted-tweet POST below
		// attaches an ACTIVE association to a line item that could be serving — the
		// PAUSED/flight gating this request expects is NOT re-applied. We do NOT PATCH
		// the line item to PAUSED here (separate endpoint; authoritative reconcile is
		// the orchestrator's job, LFXV2-2665). Surface a warning step so an operator
		// knows delivery may not be gated as expected.
		steps = append(steps, fmt.Sprintf("Reusing existing line item: %s", lineItemID))
		steps = append(steps, fmt.Sprintf("Warning: reused existing line item %s by name; its entity_status/flight dates were NOT reset to the requested PAUSED/%s–%s — it may already be ENABLED and serving; verify in X Ads Manager", lineItemID, in.StartDate, in.EndDate))
		steps = append(steps, fmt.Sprintf("Warning: bid NOT applied to reused line item %s; its existing bidding is unchanged — verify its bid strategy in X Ads Manager", lineItemID))
		if audienceExpansion != "" {
			steps = append(steps, fmt.Sprintf("Warning: audience expansion %s NOT applied to reused line item %s; its existing audience expansion is unchanged — verify it in X Ads Manager", audienceExpansion, lineItemID))
		}
		if goal != "" {
			steps = append(steps, fmt.Sprintf("Warning: goal %s with web event tag %s NOT applied to reused line item %s; its existing optimization goal is unchanged — verify it in X Ads Manager", goal, webEventTag, lineItemID))
		}
	} else {
		// X Ads v12 line_items: params go on the query string; start_time and
		// end_time are REQUIRED; bid_strategy=AUTO selects automatic bidding
		// (the field is bid_strategy in v12, not bid_type); entity_status
		// replaces the removed paused flag.
		lineItemParams := map[string]string{
			"campaign_id":   campaignID,
			"name":          lineItemName,
			"product_type":  "PROMOTED_TWEETS",
			"placements":    "ALL_ON_TWITTER",
			"objective":     "WEBSITE_CLICKS",
			"bid_strategy":  "AUTO",
			"start_time":    toIso8601Utc(in.StartDate),
			"end_time":      toIso8601Utc(in.EndDate),
			"entity_status": "PAUSED",
		}
		// MANUAL bidding: a maximum bid charged per link click. X Ads API v12 line items
		// (https://docs.x.com/x-ads-api/campaign-management/reference, POST
		// accounts/:account_id/line_items): bid_strategy MAX is the manual maximum (AUTO is X's
		// automatic bidding, TARGET a target average), pay_by names the charge unit (LINK_CLICK is
		// X's CPLC for WEBSITE_CLICKS; IMPRESSION, the default, would make the amount a CPM), and
		// bid_amount_local_micro carries the amount in micro-units of the account currency.
		if maxBidMicros > 0 {
			lineItemParams["bid_strategy"] = BidStrategyMax
			lineItemParams["pay_by"] = PayByLinkClick
			lineItemParams["bid_amount_local_micro"] = strconv.FormatInt(maxBidMicros, 10)
		}
		// Audience expansion (#564 gap 11), a documented optional line-item parameter; omitted,
		// X applies none.
		if audienceExpansion != "" {
			lineItemParams["audience_expansion"] = audienceExpansion
		}
		// Conversion optimization (#564 gap 5): goal WEBSITE_CONVERSIONS with its required
		// primary_web_event_tag, both documented optional line-item parameters; omitted, X applies
		// the objective's default goal.
		if goal != "" {
			lineItemParams["goal"] = goal
			lineItemParams["primary_web_event_tag"] = webEventTag
		}
		if err := c.pace(ctx); err != nil {
			return partialResult(), fmt.Errorf("x line item creation aborted (%s): %w", campaignStatus(), err)
		}
		resp, err := c.createRequest(ctx, "line_items", lineItemParams, false /* NOT retry-safe: the by-name lookup is above the retry loop, not inside it */)
		if err != nil {
			// An AMBIGUOUS failure (mutating 3xx/5xx or a transport error) may follow a
			// committed line-item create — word it UNCONFIRMED so a caller reconciling
			// the returned partial result verifies before retrying rather than blind-
			// creating a duplicate. A definite 4xx/pre-send error stays a plain failure.
			// Mirrors the campaign/promoted-tweet paths and the meta ad-set handling.
			if createOutcomeAmbiguous(err) {
				return partialResult(), fmt.Errorf("x line item creation UNCONFIRMED (%s; a line item may exist — verify in X Ads Manager before retrying): %w", campaignStatus(), err)
			}
			return partialResult(), fmt.Errorf("x line item creation failed (%s): %w", campaignStatus(), err)
		}
		lineItemID = extractID(resp)
		if lineItemID == "" {
			// A 2xx with no id is a malformed SUCCESS: X may have created the line item
			// but didn't return a usable id. UNCONFIRMED (verify before retrying), not a
			// clean failure — mirrors the promoted-tweet and meta campaign/ad-set no-id
			// handling.
			return partialResult(), fmt.Errorf("x line item creation UNCONFIRMED (%s; X returned a 2xx with no line item ID — it may exist; verify in X Ads Manager before retrying)", campaignStatus())
		}
		if maxBidMicros > 0 {
			steps = append(steps, fmt.Sprintf("Line item created: %s (PAUSED, ALL_ON_TWITTER, MAX bid %s per link click)", lineItemID, strconv.FormatFloat(in.MaxBid, 'f', -1, 64)))
		} else {
			steps = append(steps, fmt.Sprintf("Line item created: %s (PAUSED, ALL_ON_TWITTER, AUTO bid)", lineItemID))
		}
		if audienceExpansion != "" {
			steps = append(steps, fmt.Sprintf("Line item %s sent with audience expansion %s", lineItemID, audienceExpansion))
		}
		if goal != "" {
			steps = append(steps, fmt.Sprintf("Line item %s sent with goal %s and primary web event tag %s", lineItemID, goal, webEventTag))
		}
	}

	// Step 3b: the create-time targeting criteria (#564), BEFORE any tweet is authored or
	// promoted: a create whose targeting failed must not publish a tweet, the one artifact a retry
	// cannot take back. On a REUSED line item — typically the retry of a create whose targeting
	// stopped part-way — the criteria it already holds are read back first and only the missing
	// ones are posted, so the retry finishes the targeting instead of promoting a tweet on a line
	// item that serves worldwide. A read that fails stops the create here, before the tweet.
	if len(criteria) > 0 {
		pending := criteria
		if lineItemReused {
			// Only a PAUSED line item is re-targeted. Reuse does not reset entity_status, so a
			// reused line item may already be serving its earlier promoted tweet; adding criteria
			// to it changes a live audience, and a failure part-way would leave that audience
			// half-changed. Not PAUSED, or a status that cannot be read, is for an operator.
			status, serr := c.lineItemEntityStatus(ctx, lineItemID)
			if serr != nil {
				steps = append(steps, fmt.Sprintf("Targeting NOT applied to reused line item %s: its status could not be read, so its targeting was not changed and nothing was authored or promoted; verify the line item in X Ads Manager", lineItemID))
				return partialResult(), fmt.Errorf("x targeting not confirmed (%s, %s; its status could not be read, so its targeting was not changed and nothing was authored or promoted): verify the line item in X Ads Manager: %w: %w",
					campaignStatus(), lineItemStatus(), ErrCreateTargetingIncomplete, serr)
			}
			if status != "PAUSED" {
				// X's status is upstream text: only a value from X's documented set is named.
				shown := "in an unrecognised state"
				switch status {
				case "ACTIVE", "DRAFT", "DELETED":
					shown = status
				}
				steps = append(steps, fmt.Sprintf("Targeting NOT applied to reused line item %s: it is %s, not PAUSED, so its targeting was not changed and nothing was authored or promoted; reconcile its targeting in X Ads Manager", lineItemID, shown))
				return partialResult(), fmt.Errorf("x targeting not applied (%s, %s; it is %s, not PAUSED, so its targeting was not changed and nothing was authored or promoted): reconcile the line item's targeting in X Ads Manager: %w",
					campaignStatus(), lineItemStatus(), shown, ErrCreateTargetingIncomplete)
			}
			live, lerr := c.ListLineItemTargetingCriteria(ctx, lineItemID)
			if lerr != nil {
				steps = append(steps, fmt.Sprintf("Targeting NOT confirmed on reused line item %s: its existing targeting criteria could not be read, so nothing was authored or promoted; verify its targeting in X Ads Manager before retrying", lineItemID))
				return partialResult(), fmt.Errorf("x targeting not confirmed (%s, %s; its existing targeting criteria could not be read, so nothing was authored or promoted): verify the line item's targeting in X Ads Manager before retrying: %w: %w",
					campaignStatus(), lineItemStatus(), ErrCreateTargetingIncomplete, lerr)
			}
			// A different AGE bucket or GENDER already on the line item is refused here, before
			// any criterion is written: X holds one of each per line item, so adding the
			// requested one would fail part-way (or widen/change the audience) after the
			// criteria ahead of it had already changed the targeting. An identical one is kept.
			if cr, conflict := conflictingSingleValue(criteria, live); conflict {
				steps = append(steps, fmt.Sprintf("Targeting NOT applied to reused line item %s: it already holds a different %s criterion than the requested %s, and X allows only one per line item, so its targeting was not changed and nothing was authored or promoted; reconcile its targeting in X Ads Manager", lineItemID, cr.targetingType, cr.label))
				return partialResult(), fmt.Errorf("x targeting not applied (%s, %s; it already holds a different %s criterion than the requested %s, so its targeting was not changed and nothing was authored or promoted): reconcile the line item's targeting in X Ads Manager: %w",
					campaignStatus(), lineItemStatus(), cr.targetingType, cr.label, ErrCreateTargetingIncomplete)
			}
			pending = missingCriteria(criteria, live)
			if have := len(criteria) - len(pending); have > 0 {
				steps = append(steps, fmt.Sprintf("Reused line item %s already holds %d of the %d requested targeting criteria; adding the other %d", lineItemID, have, len(criteria), len(pending)))
			}
		}
		for i, cr := range pending {
			if err := c.createTargetingCriterion(ctx, lineItemID, cr); err != nil {
				state := "failed"
				if createOutcomeAmbiguous(err) {
					state = "UNCONFIRMED (it may have been applied)"
				}
				applied := len(criteria) - len(pending) + i
				steps = append(steps, fmt.Sprintf("Targeting INCOMPLETE on line item %s: %d of %d criteria applied, %s %s; nothing was authored or promoted. Do not enable the line item until its targeting is completed in X Ads Manager", lineItemID, applied, len(criteria), cr.label, state))
				return partialResult(), fmt.Errorf("x targeting incomplete (%s, %s; %d of %d criteria applied, %s %s): do not enable the line item until its targeting is completed in X Ads Manager: %w: %w",
					campaignStatus(), lineItemStatus(), applied, len(criteria), cr.label, state, ErrCreateTargetingIncomplete, err)
			}
			steps = append(steps, fmt.Sprintf("Targeting added to line item %s: %s", lineItemID, cr.label))
		}
	}

	// Step 4: promote a tweet — either the caller's existing TweetID, or (when
	// that is empty) a NEW promoted-only tweet authored from TweetText. in.TweetID
	// was already trimmed AND format-validated (numeric) in the up-front
	// validation block, so a whitespace-only value ("   ") is treated as absent,
	// a padded value (" 123 ") is sent as "123", and a non-numeric value never
	// reaches here — it fails before the campaign + line item are created.
	// composedTweetText was similarly precomputed and validated up front.
	tweetID := in.TweetID
	var promotedTweetWarning string
	// authoredTweetID and promotedTweetID are declared above the partialResult closure, not
	// here, so an abort after a successful authoring or promotion still returns their ids.

	if tweetID != "" && strings.TrimSpace(in.TweetText) != "" {
		// Explicit TweetID always wins (mirrors the reddit client's
		// PostURL-beats-ImageURL precedence) — the supplied tweet is promoted
		// as-is and no new tweet is authored. composedTweetText is only computed
		// (and validated) when TweetID is empty, so it is intentionally NOT
		// checked here — an unused, possibly-malformed TweetText must not fail an
		// otherwise-valid campaign (see the up-front validation block).
		steps = append(steps, "Both an explicit tweet ID and tweet text were supplied; the explicit tweet ID is promoted and the tweet text is ignored")
	}

	// Step 4 reuse (LFXV2-2665). A promoted tweet has no name, but its parent line item
	// is found by its deterministic one, so on a REUSED line item the associations an
	// earlier attempt made are read back (listPromotedTweets) before anything is authored
	// or promoted. A FRESH line item was created moments ago by this call and cannot hold
	// one, so the read runs only on reuse and a first create is unchanged.
	//
	//   - authoring requested, exactly ONE live association: an earlier attempt authored
	//     and promoted that tweet, so it is reused — no second tweet is published under
	//     the LF handle and no second creative starts spending. Its copy and image are NOT
	//     compared with this request (X re-wraps links, so text equality proves nothing);
	//     a warning step says so, as the campaign and line-item reuse warnings do.
	//   - authoring requested, TWO OR MORE: which one is this brief's cannot be told, so
	//     nothing is authored or promoted and the operator is told to verify. Never a guess.
	//   - explicit TweetID already associated: that association is reused, not re-POSTed
	//     (the re-POST answers DUPLICATE_PROMOTABLE_ENTITY, which cannot be read as this
	//     line item's). Two associations of the same tweet are refused the same way.
	//   - the read fails: when authoring, an existing association cannot be ruled out,
	//     so nothing is authored or promoted (non-fatal, like every Step 4 degrade); with
	//     an explicit TweetID the POST still goes out, since nothing is published and a
	//     repeat is refused by X as DUPLICATE_PROMOTABLE_ENTITY.
	//
	// What this still cannot find is a tweet that was PUBLISHED but never PROMOTED (an
	// authoring outcome that was lost, or an abort between authoring and promotion): it
	// has no parent to be found through. Those paths return the tweet's id in
	// AuthoredTweetID with instructions to pass it back as tweetId (authoredTweetStatus),
	// and an UNCONFIRMED authoring tells the operator to verify before retrying.
	// Step 4 for tweet variants (#564 gap 10). With variants, TweetID and TweetText are empty
	// (NormalizeTweetVariants), so none of the single-tweet branches below run.
	if len(composedVariants) > 0 {
		var aborted error
		promotedTweets, promotedTweetWarning, aborted = c.promoteTweetVariants(ctx, composedVariants, in.AsUserID, mediaKey, ensureCard, lineItemID, lineItemReused, &steps)
		// The single fields repeat the FIRST authored / promoted variant, and they are filled
		// BEFORE the abort check so a partial result carries them too (PromotedTweets' contract).
		for _, r := range promotedTweets {
			if authoredTweetID == "" && r.Authored {
				authoredTweetID = r.TweetID
			}
			if promotedTweetID == "" && r.PromotedTweetID != "" {
				promotedTweetID = r.PromotedTweetID
			}
		}
		if aborted != nil {
			return partialResult(), fmt.Errorf("x tweet variants aborted (%s / %s%s): %w", campaignStatus(), lineItemStatus(), authoredTweetsStatus(promotedTweets), aborted)
		}
		if promotedTweetID == "" {
			steps = append(steps, fmt.Sprintf("Destination URL template (sanitized — utm_* only; reapply any required params from the brief's registration URL): %s", displayTwitterUtmURL(in)))
		}
	}

	var promotedReused bool
	step4Blocked := false
	if lineItemReused && (tweetID != "" || composedTweetText != "") {
		existing, lookupErr := c.listPromotedTweets(ctx, lineItemID)
		switch {
		case lookupErr != nil && tweetID != "":
			// An explicit tweet publishes nothing, so there is no second tweet to prevent,
			// and a re-POST of an association that already exists here is refused by X as
			// DUPLICATE_PROMOTABLE_ENTITY (handled below) rather than duplicated. Promote.
			steps = append(steps, fmt.Sprintf("Could not read reused line item %s's existing promoted tweets (%s); promoting tweet %s anyway — X reports an existing association as a duplicate", lineItemID, lookupErr.Error(), tweetID))
		case lookupErr != nil:
			step4Blocked = true
			promotedTweetWarning = fmt.Sprintf("could not read the promoted tweets already on reused line item %s (%s) — nothing was authored or promoted, because an association from an earlier attempt cannot be ruled out; verify in X Ads Manager before retrying", lineItemID, lookupErr.Error())
			steps = append(steps, fmt.Sprintf("Promoted tweet step skipped: the reused line item's existing promoted tweets could not be read (%s) — verify in X Ads Manager", lookupErr.Error()))
		case tweetID != "":
			switch matches := promotedTweetsFor(existing, tweetID); len(matches) {
			case 0:
			case 1:
				promotedReused = true
				promotedTweetID = matches[0].ID
				steps = append(steps, fmt.Sprintf("Reusing promoted tweet %s already on reused line item %s (tweet: %s) — not re-posted", promotedTweetID, lineItemID, tweetID))
			default:
				step4Blocked = true
				promotedTweetWarning = fmt.Sprintf("tweet %s is promoted more than once on reused line item %s — nothing was promoted; verify in X Ads Manager", tweetID, lineItemID)
				steps = append(steps, fmt.Sprintf("Promoted tweet step refused: tweet %s has more than one association on reused line item %s — verify in X Ads Manager", tweetID, lineItemID))
			}
		default:
			switch len(existing) {
			case 0:
			case 1:
				promotedReused = true
				tweetID = existing[0].TweetID
				promotedTweetID = existing[0].ID
				steps = append(steps, fmt.Sprintf("Reusing promoted tweet %s already on reused line item %s (tweet: %s) — no new tweet authored", promotedTweetID, lineItemID, tweetID))
				steps = append(steps, fmt.Sprintf("Warning: reused existing promoted tweet %s; its copy/image were NOT compared with this request's — verify in X Ads Manager", tweetID))
			default:
				step4Blocked = true
				promotedTweetWarning = fmt.Sprintf("reused line item %s already promotes %d tweets, so which one an earlier attempt authored cannot be told — no tweet was authored or promoted; verify in X Ads Manager", lineItemID, len(existing))
				steps = append(steps, fmt.Sprintf("Tweet authoring refused: reused line item %s already promotes %d tweets — verify in X Ads Manager", lineItemID, len(existing)))
			}
		}
	}

	if tweetID == "" && composedTweetText != "" && !step4Blocked {
		// Resolution stays HERE, after the campaign and line item exist, rather than
		// moving into the up-front validation block. A resolve failure is a non-fatal
		// degrade — a PAUSED campaign and line item plus instructions to post the
		// tweet manually — and that is the same treatment an authoring failure gets
		// three lines below. Hoisting it would turn one of those two sibling outcomes
		// into a hard "nothing created" failure while the other kept degrading, for no
		// gain: the campaign and line item are found-or-created BY NAME, so the retry
		// this degrade invites reuses them rather than accumulating duplicates.
		//
		// It runs BEFORE pace, and that order is load-bearing. pace RESERVES the next
		// write slot; it does not hold one open. With the reservation taken first, the
		// promotable_users GET sat between the reservation and the write it was meant
		// to space out, and a concurrent writer sharing this client (the dispatch layer
		// shares one per connection, deliberately — see internal-platform-twitter) could
		// reserve and issue inside that window, so the two writes landed together and
		// rebuilt the burst the pacer exists to prevent. Reads are not paced and cost
		// nothing to move, so the fix is simply to finish the read first and reserve
		// immediately before the write.
		asUserID, resolveErr := c.resolvePromotableUser(ctx, in.AsUserID)
		// The website card (#564 gap 6), only now that a tweet is about to be authored.
		var tweetCardURI string
		var cardErr error
		if resolveErr == nil && ensureCard != nil {
			tweetCardURI, cardErr = ensureCard()
		}
		if resolveErr != nil {
			promotedTweetWarning = fmt.Sprintf("could not author a tweet: %s — post one manually, then add it as a promoted tweet in X Ads Manager", resolveErr.Error())
			steps = append(steps, fmt.Sprintf("Tweet authoring skipped: %s", resolveErr.Error()))
		} else if cardErr != nil {
			promotedTweetWarning = websiteCardFailure(cardErr)
			steps = append(steps, "Tweet authoring skipped: "+promotedTweetWarning)
		} else {
			if err := c.pace(ctx); err != nil {
				return partialResult(), fmt.Errorf("x tweet authoring aborted (%s / %s): %w", campaignStatus(), lineItemStatus(), err)
			}
			resp, authorErr := c.createNullcastTweet(ctx, composedTweetText, asUserID, mediaKey, tweetCardURI)
			switch {
			case authorErr != nil && createOutcomeAmbiguous(authorErr):
				// An AMBIGUOUS failure may follow a committed tweet publish — a blind
				// retry could publish a SECOND tweet under the LF handle. Surface
				// UNCONFIRMED so the caller verifies in X Ads Manager (and deletes any
				// stray tweet not attached to an ad) before retrying, rather than the
				// "safe to retry" wording used for a definite rejection.
				promotedTweetWarning = fmt.Sprintf("tweet authoring is UNCONFIRMED: the request may have reached X but its outcome is unknown (%s) — a tweet MAY have been published; verify in X Ads Manager before retrying, and delete any stray tweet not attached to an ad", authorErr.Error())
				steps = append(steps, fmt.Sprintf("Tweet authoring UNCONFIRMED (%s) — verify in X Ads Manager before retrying", authorErr.Error()))
			case authorErr != nil:
				// A DEFINITE failure (4xx rejection or pre-send error): no tweet was
				// published, so it is safe to retry or compose one manually.
				promotedTweetWarning = fmt.Sprintf("tweet authoring failed: %s — post one manually, then add it as a promoted tweet in X Ads Manager", authorErr.Error())
				steps = append(steps, fmt.Sprintf("Tweet authoring failed: %s", authorErr.Error()))
			default:
				authoredTweetID = extractTweetID(resp)
				if authoredTweetID == "" {
					// A 2xx with no id is a malformed SUCCESS: a tweet may have been
					// published without a usable id returned. UNCONFIRMED, not a clean
					// failure — mirrors the promoted-tweet no-id handling below.
					promotedTweetWarning = "tweet authoring is UNCONFIRMED: X returned a 2xx with no tweet ID (malformed response) — a tweet MAY have been published; verify in X Ads Manager before retrying, and delete any stray tweet not attached to an ad"
					steps = append(steps, "Tweet authoring UNCONFIRMED (2xx with no ID, malformed response) — verify in X Ads Manager before retrying")
				} else {
					tweetID = authoredTweetID
					steps = append(steps, fmt.Sprintf("Authored promoted-only tweet: %s (nullcast — not visible on the public timeline or to followers)", authoredTweetID))
				}
			}
		}
	}

	if tweetID != "" && !step4Blocked && !promotedReused {
		if err := c.pace(ctx); err != nil {
			// The campaign AND line item are already created (both PAUSED), and when
			// this call authored the tweet, so is that. Returning a nil result would
			// discard every one of those IDs, preventing cleanup/reconciliation and
			// letting a caller retry create a duplicate. Return a partial result
			// carrying them (and the steps so far) alongside the wrapped error.
			//
			// The authored tweet is named in the message as well as the struct: it is
			// the one artifact here that a retry will NOT reuse, so an operator
			// reading only the error still learns a tweet is live and needs either
			// promoting or deleting.
			return partialResult(), fmt.Errorf("x promoted tweet creation aborted (%s / %s%s): %w", campaignStatus(), lineItemStatus(), authoredTweetStatus(authoredTweetID), err)
		}
		// The promoted_tweets endpoint does not accept entity_status; the API
		// creates the association ACTIVE. Delivery is still gated by the PAUSED
		// line item above, so we intentionally send only the association params.
		// On a REUSED line item an association this tweet already has is found above
		// and reused instead of re-POSTed, so this POST runs only when the read found
		// none; a duplicate can still come back (a race, or the tweet promoted by a
		// DIFFERENT line item) and is handled below.
		resp, err := c.createRequest(ctx, "promoted_tweets", map[string]string{
			"line_item_id": lineItemID,
			"tweet_ids":    tweetID,
		}, false /* NOT idempotent: DUPLICATE_PROMOTABLE_ENTITY does not name the holder */)
		switch {
		case err != nil && isDuplicatePromotedTweetErr(err):
			// X reports the tweet is already promoted (DUPLICATE_PROMOTABLE_ENTITY).
			// This is NOT proof the tweet is attached to THIS line item — X returns
			// the same code when the tweet is promoted by a DIFFERENT line item — so
			// we do NOT treat it as idempotent success. Surface a warning (step +
			// result field) so the association is verified manually. Non-fatal: the
			// campaign and line item still return.
			promotedTweetWarning = fmt.Sprintf("promoted-tweet association for tweet %s may already exist (X returned DUPLICATE_PROMOTABLE_ENTITY), possibly on a different line item — verify manually in X Ads Manager", tweetID)
			steps = append(steps, fmt.Sprintf("Promoted tweet reported as duplicate for line item %s (tweet: %s) — the association may already exist (possibly on a different line item); verify manually in X Ads Manager", lineItemID, tweetID))
		case err != nil && createOutcomeAmbiguous(err):
			// An AMBIGUOUS failure (mutating 3xx/5xx or a post-connection transport
			// error): X may have RECEIVED and created the promoted-tweet association
			// before the error. This POST is not find-or-create, so a blind retry
			// could duplicate it — surface it as UNCONFIRMED ("may exist") so the
			// caller reconciles rather than re-creating. Mirrors the meta/reddit
			// clients' ambiguous-create handling.
			promotedTweetWarning = fmt.Sprintf("promoted-tweet association for tweet %s is UNCONFIRMED: the create request may have reached X but its outcome is unknown (%s) — it MAY have been created; verify in X Ads Manager before retrying to avoid a duplicate", tweetID, err.Error())
			steps = append(steps, fmt.Sprintf("Promoted tweet creation UNCONFIRMED for tweet %s (%s) — verify in X Ads Manager before retrying", tweetID, err.Error()))
		case err != nil:
			// A DEFINITE failure (a 4xx rejection or a pre-send error): the
			// association was NOT created. Record a warning so the caller sees the
			// promoted tweet must be added manually, but it is safe to retry.
			promotedTweetWarning = fmt.Sprintf("promoted-tweet POST failed for tweet %s: %s", tweetID, err.Error())
			steps = append(steps, fmt.Sprintf("Promoted tweet creation failed: %s — add manually in X Ads Manager", err.Error()))
		default:
			promotedTweetID = extractPromotedTweetID(resp)
			if promotedTweetID != "" {
				steps = append(steps, fmt.Sprintf("Promoted tweet created: %s (tweet: %s; created ACTIVE by the API but held from serving by the PAUSED line item)", promotedTweetID, tweetID))
			} else {
				// A 2xx response missing data.id is a malformed SUCCESS: the POST
				// reached X and returned 2xx, so the association MAY have been created —
				// X just didn't return a usable id. This is UNCONFIRMED, NOT a clean
				// failure: telling the operator to "add it manually" would invite the
				// duplicate this classification exists to prevent (a manual re-add on top
				// of an association X already made). Surface it with the same verify-
				// before-retry wording as the ambiguous-error branch so it is reconciled,
				// not blindly re-created. Non-fatal: the campaign + line item still return.
				promotedTweetWarning = fmt.Sprintf("promoted-tweet association for tweet %s is UNCONFIRMED: X returned a 2xx with no promoted-tweet ID (malformed response) — it MAY have been created; verify in X Ads Manager before retrying to avoid a duplicate", tweetID)
				steps = append(steps, fmt.Sprintf("Promoted tweet creation UNCONFIRMED for tweet %s (2xx with no ID, malformed response) — verify in X Ads Manager before retrying", tweetID))
			}
		}
	} else if tweetID == "" && len(composedVariants) == 0 {
		// No tweet was promoted, so the operator is in the manual workflow. The two
		// steps below are gated SEPARATELY, because they answer different questions
		// and only one of them is specific to how we got here.
		if composedTweetText == "" {
			// Neither an explicit TweetID nor TweetText was supplied — the historical
			// manual workflow. When TweetText WAS supplied but authoring failed, the
			// authoring branch above already recorded a self-contained warning/step;
			// this generic "no tweet ID provided" message would be misleading there
			// (it reads as if nothing was even attempted), so it is gated out.
			steps = append(steps, "No tweet ID provided — post a tweet manually, then add it as a promoted tweet in X Ads Manager")
		}
		// The destination template is NOT gated on that condition. Every degrade above
		// — authoring refused, failed, or UNCONFIRMED — tells the operator to post a
		// tweet manually, and this is the only place they are handed the UTM'd
		// destination to put in it. Gating it alongside the sentence above gave the
		// tweetText caller strictly LESS than the caller who supplied nothing, in the
		// very same manual workflow, leaving them to rebuild the utm_* set by hand —
		// exactly the divergence twitterUTMParams exists to prevent.
		//
		// Use the SANITIZED display URL for the persisted step — the raw registration
		// URL can carry secrets in its userinfo/query/fragment, and Steps is written to
		// the unencrypted campaigns.result column. It is a TEMPLATE (only the generated
		// utm_* params survive; the brief URL's original query/fragment are dropped), so
		// tell the operator to reapply any required routing params from the brief's
		// original registration URL — mirrors the reddit manual workflow.
		steps = append(steps, fmt.Sprintf("Destination URL template (sanitized — utm_* only; reapply any required params from the brief's registration URL): %s", displayTwitterUtmURL(in)))
	}

	return &CampaignResult{
		Platform:             "twitter-ads",
		CampaignName:         campaignName,
		CampaignID:           campaignID,
		LineItemName:         lineItemName,
		LineItemID:           lineItemID,
		AuthoredTweetID:      authoredTweetID,
		MediaKey:             mediaKey,
		PromotedTweetID:      promotedTweetID,
		PromotedTweets:       promotedTweets,
		CardURI:              cardURI,
		PromotedTweetWarning: promotedTweetWarning,
		Reused:               campaignReused || lineItemReused,
		BidApplied:           !lineItemReused,
		AccountID:            c.account.AccountID,
		TwitterURL:           AdsManagerURL,
		Steps:                steps,
	}, nil
}

// AccountID reports the ad account id this client is bound to. Exposed so a caller holding
// only the client can compare it against the account a persisted campaign records — see the
// dispatcher's twitterCreationAccountID and the account-provenance guard that uses it.
// Mirrors microsoft.Client.AccountID.
func (c *Client) AccountID() string { return c.account.AccountID }

// verifyAccount performs a best-effort account lookup, appending a step. It goes
// through doRequest (an empty path targets the account root) so it gets the SAME
// OAuth1 signing and 429 rate-limit retry/backoff as every other call — unlike
// the earlier version, which fired httpClient.Do directly and thus skipped the
// shared retry path. All failures remain non-fatal (mirrors the TS Step 1
// try/catch): doRequest surfaces a non-2xx status as an error, which is recorded
// here as a warning step and NOT propagated, so verification never aborts
// CreateCampaign.
func (c *Client) verifyAccount(ctx context.Context, steps *[]string) {
	resp, err := c.request(ctx, http.MethodGet, "")
	if err != nil {
		*steps = append(*steps, fmt.Sprintf("Account verification warning: %s", err.Error()))
		return
	}
	name := c.account.AccountID
	if resp != nil && len(resp.Data) > 0 {
		var obj struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(resp.Data, &obj); err == nil && obj.Name != "" {
			name = obj.Name
		}
	}
	*steps = append(*steps, fmt.Sprintf("Account verified: %s", name))
}

// extractID reads data.id from a response envelope.
func extractID(resp *apiResponse) string {
	if resp == nil || len(resp.Data) == 0 {
		return ""
	}
	var obj struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(resp.Data, &obj); err == nil {
		return obj.ID
	}
	return ""
}

// extractTweetID returns the id of a tweet created via accounts/:id/tweet.
// The response is wrapped in {"data": ...} like every other endpoint, but the
// tweet object inside carries a NUMERIC "id" (a legacy v1.1-shaped tweet
// object, unlike every other Ads API entity's string id) — extractID's
// string-typed "id" field silently fails to unmarshal against it, returning
// "" even though Data holds a valid tweet. Read id_str instead: X's own
// string-typed escape hatch for the same value, present on every tweet object
// specifically because the numeric id can exceed float64's exact-integer range.
//
// The extracted value is held to the SAME shape an explicit TweetID must satisfy —
// tweetIDRe plus the int64 range check — because it is used the same way: it is
// promoted via promoted_tweets, recorded in AuthoredTweetID, and persisted into the
// campaign's Steps as the id an operator will look up. The caller only tests it for
// emptiness, so without this an arbitrary non-numeric string in a 2xx body (a proxy's
// error document, a field X reshapes) would be reported as a CONFIRMED authored tweet
// and then fail at promoted_tweets — after the campaign and line item exist, which is
// exactly what validating the explicit id up front was meant to prevent. An invalid
// value returns "" and so takes the existing malformed-2xx path, where the create is
// reported as UNCONFIRMED rather than as a success carrying an id that is not one.
// Nothing echoes the rejected value: it is upstream response text.
func extractTweetID(resp *apiResponse) string {
	if resp == nil || len(resp.Data) == 0 {
		return ""
	}
	var obj struct {
		IDStr string `json:"id_str"`
	}
	if err := json.Unmarshal(resp.Data, &obj); err != nil {
		return ""
	}
	id := strings.TrimSpace(obj.IDStr)
	if !tweetIDRe.MatchString(id) {
		return ""
	}
	if _, err := strconv.ParseInt(id, 10, 64); err != nil {
		return ""
	}
	return id
}

// isDuplicatePromotedTweetErr reports whether err from a promoted_tweets POST is
// X's DUPLICATE_PROMOTABLE_ENTITY rejection. It checks the typed apiError's
// machine-readable error codes (not the — no-longer-surfaced — body). A match does
// NOT prove this tweet is attached to THIS line item: X returns this code when the
// tweet is already promoted by a DIFFERENT line item, so it cannot be treated as
// idempotent success — callers surface it as a warning to verify manually rather
// than as an unqualified success. NOTE: true cross-call idempotency (idempotency
// keys sent to X) is tracked in LFXV2-2665.
//
// The match is gated to a DEFINITE 4xx status: X documents this code as a 400
// validation rejection, and the CreateCampaign switch evaluates this branch BEFORE
// createOutcomeAmbiguous. Without the gate, a mutating 3xx/5xx response that
// happened to carry this code (e.g. an intercepting proxy) would be reported as a
// known duplicate instead of the required UNCONFIRMED outcome — silently dropping
// the ambiguity for exactly the case that must stay ambiguous. On a 3xx/5xx the
// create may have committed, so we must NOT assert "duplicate"; let it fall through
// to createOutcomeAmbiguous.
func isDuplicatePromotedTweetErr(err error) bool {
	var ae *apiError
	// A 429 is EXCLUDED even if it carries DUPLICATE_PROMOTABLE_ENTITY: after rate-limit
	// retries are exhausted the throttled promoted_tweets POST may already have committed,
	// so it must NOT be reported as a known-duplicate. In the promoted-tweet switch it
	// then falls to createOutcomeAmbiguous, which classifies a mutating 429 as AMBIGUOUS
	// (UNCONFIRMED / verify-before-retry) — the intended outcome — rather than a definite
	// failure. Known-error-code matching is gated on a definitive (non-429) status.
	return errors.As(err, &ae) &&
		ae.StatusCode >= 400 && ae.StatusCode < 500 &&
		ae.StatusCode != http.StatusTooManyRequests &&
		ae.hasErrorCode(errCodeDuplicatePromotableEntity)
}

// extractPromotedTweetID reads the promoted tweet id, which the X Ads API
// returns as an array (data[0].id) or occasionally a single object.
func extractPromotedTweetID(resp *apiResponse) string {
	if resp == nil || len(resp.Data) == 0 {
		return ""
	}
	var arr []struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(resp.Data, &arr); err == nil {
		if len(arr) > 0 {
			return arr[0].ID
		}
		return ""
	}
	return extractID(resp)
}

// resolvePromotableUser decides which X user id should author a nullcast
// tweet on this ad account, via GET accounts/:id/promotable_users. It fails
// closed rather than guessing: if pinned is non-empty, it must appear among
// the account's promotable users, or the call is refused; if empty and
// exactly one user is returned, that one is used; if empty and several are
// returned, the call is refused so a caller can pin one. Never returns a user
// id this call didn't itself verify against the account's promotable-user
// list.
//
// Its errors carry COUNTS, never the user ids themselves. These strings travel
// all the way out to an operator-facing warning on the campaign response and
// into `steps`, which is persisted and rendered in the UI — so naming the
// candidates published the account's promotable X user ids to every reader of
// that campaign, including ones with no standing to see which handles the
// account can post as. The count is what makes the message actionable ("there
// is more than one, pin one"); the ids only ever needed to be visible in X Ads
// Manager, where the operator setting asUserId is already looking.
//
// It PAGINATES, where it used to read page one and treat it as the whole list.
// A pinned user sitting on page two was reported as not promotable at all, and
// the single-candidate shortcut fired on an account whose second page held
// more — picking an author the caller never chose. The walk is bounded by
// maxListPages and dedupes cursors, exactly as findByName and ListAdAccounts
// do.
//
// It differs from ListAdAccounts deliberately on ONE point: cursorUnknowable
// ends the walk rather than failing it. ListAdAccounts is picking from a set
// whose truncation is invisible and so refuses to conclude; here the code
// paginated not at all until now, so every response shape that works today
// reached a decision from page one. Turning an absent or empty next_cursor
// into a hard error would break live accounts to fix a case that cannot be
// worse than the status quo. What is read stays a superset of what was read
// before, and the failure modes stay the ones the caller already handles.
func (c *Client) resolvePromotableUser(ctx context.Context, pinned string) (string, error) {
	var ids []string
	cursor := ""
	seen := map[string]struct{}{}
	// enumerated records that the walk ended because the LIST ended, rather than
	// because the page cap cut it short. Falling out of the loop otherwise looks
	// identical to a clean finish, and every conclusion below — "not among them",
	// "none at all", and above all the single-candidate auto-pick — is a claim about
	// the WHOLE list that a truncated one cannot support.
	enumerated := false
	// endConfirmed is the STRONGER claim: the list is known to have ENDED, rather than
	// merely having stopped producing a cursor this client can interpret. Only the
	// single-candidate auto-pick needs it — see the switch below. It is satisfied two
	// ways, and they are the same two findByName already relies on: an explicit
	// cursorExhausted, or a SHORT page, which X documents as conclusively the last one
	// ("If less than count entities are returned in the current page of the result set,
	// the next_cursor value will be null"). A FULL page owing a cursor and not giving
	// one is the ambiguous case, and the only one that blocks the pick.
	endConfirmed := false
	// count is requested explicitly so the short-page test above has a denominator.
	// Under X's default page size the same body is short or full depending on a number
	// this client never saw, which is not evidence anything may be concluded from.
	countedPath := "promotable_users?count=" + strconv.Itoa(listPageSize)
	for page := 0; page < maxListPages; page++ {
		resp, err := c.requestPage(ctx, countedPath, cursor)
		if err != nil {
			return "", fmt.Errorf("looking up promotable users: %w", err)
		}
		if resp == nil {
			// No body at all: there is no page to be short or full and no cursor to
			// read, so this ends the walk on the same footing an empty page would.
			// ids is whatever earlier pages held — with none, the tail reports the
			// account as having no promotable users, which is what an empty list is.
			enumerated = true
			endConfirmed = true
			break
		}
		var users []struct {
			UserID string `json:"user_id"`
		}
		if len(resp.Data) > 0 {
			if err := json.Unmarshal(resp.Data, &users); err != nil {
				return "", fmt.Errorf("decoding promotable users: %w", err)
			}
		}
		// A body with no `data` field, or an explicit `data: null`, leaves users NIL —
		// and a nil slice is not an empty page. An empty page is X saying "there are no
		// more"; a missing data field is X not answering, and reading the second as the
		// first is how a page-one-of-one user gets auto-selected off the back of a
		// malformed terminal response. findByName already refuses that shape for exactly
		// this reason, and identity selection here has strictly more to lose: the wrong
		// answer publishes a tweet under a handle the caller never chose.
		if users == nil {
			return "", fmt.Errorf("x returned a promotable-users page with no data field, so this account's promotable users cannot be confirmed; set asUserId to pick the author explicitly")
		}
		for _, u := range users {
			if u.UserID != "" {
				ids = append(ids, u.UserID)
			}
		}
		// A pinned id can be confirmed the moment it is seen; there is no reason to
		// walk the remaining pages to answer a membership question.
		if pinned != "" {
			for _, id := range ids {
				if id == pinned {
					return pinned, nil
				}
			}
		}
		if verdict := cursorVerdict(resp); verdict != cursorMore {
			enumerated = true
			endConfirmed = verdict == cursorExhausted || len(users) < listPageSize
			break
		}
		if _, dup := seen[resp.NextCursor]; dup {
			// The cursor's VALUE is deliberately absent: it is upstream response text
			// and this error is persisted. Mirrors ListAdAccounts' phrasing.
			return "", fmt.Errorf("x promotable-user listing did not terminate (repeated page cursor)")
		}
		seen[resp.NextCursor] = struct{}{}
		cursor = resp.NextCursor
	}
	if !enumerated {
		// The cap was reached with another page still outstanding, so what was read is
		// a prefix of the list, not the list. findByName refuses on the same footing
		// rather than reporting a not-found it cannot stand behind.
		return "", fmt.Errorf("x promotable-user listing exceeded %d pages with more results remaining, so this account's promotable users could not be fully enumerated; check them in X Ads Manager", maxListPages)
	}
	// Every conclusion below is a claim about the WHOLE list, and the walk may have
	// stopped on a page that said nothing about whether more exist. A FULL page owes a
	// cursor under X's contract, so a full page with an unknowable one leaves the list
	// unconfirmed — refuse rather than report a not-found or pick an author from it.
	// A SHORT page is conclusively last on X's own documented rule and needs no cursor,
	// which is what keeps ordinary small accounts working; see endConfirmed.
	if !endConfirmed {
		return "", fmt.Errorf("x returned a full page of promotable users with no next_cursor it gives a meaning to (absent or empty, not the documented null), so this account's promotable users cannot be confirmed complete; set asUserId to pick the author explicitly")
	}
	if pinned != "" {
		return "", fmt.Errorf("the configured asUserId is not among this account's %d promotable users; check the account's promotable users in X Ads Manager", len(ids))
	}
	switch len(ids) {
	case 0:
		return "", fmt.Errorf("account %s has no promotable users to author a tweet as", c.account.AccountID)
	case 1:
		return ids[0], nil
	default:
		return "", fmt.Errorf("account %s has %d promotable users; set asUserId to pick one", c.account.AccountID, len(ids))
	}
}

// createNullcastTweet authors a new promoted-only tweet via the X Ads API's
// account-scoped tweet-create endpoint. nullcast is ALWAYS sent explicitly as
// "true" — never relied on as a default — because the failure mode of an
// omitted/wrong value is a real tweet published to the LF handle's public
// timeline. It does not classify its own error/response; the caller applies
// the same ambiguous/definite/duplicate handling used for the promoted_tweets
// POST.
func (c *Client) createNullcastTweet(ctx context.Context, text, asUserID, mediaKey, cardURI string) (*apiResponse, error) {
	params := map[string]string{
		"text":     text,
		"nullcast": "true",
	}
	if asUserID != "" {
		params["as_user_id"] = asUserID
	}
	// media_keys attaches the creative image; the key is a Media Library entry this call
	// confirmed or created (media.go), which is what X requires of it.
	//
	// A website card (#564 gap 6) carries the media itself, so with card_uri the media_keys
	// parameter is not also sent.
	if cardURI != "" {
		params["card_uri"] = cardURI
	} else if mediaKey != "" {
		params["media_keys"] = mediaKey
	}
	// idempotent=FALSE, as it is for all three of the other creates — none of this
	// client's create endpoints is declared retry-safe. Campaign and line-item creates
	// are found-or-created by name, but that lookup runs above the request layer's retry
	// loop and a retry from inside it re-POSTs regardless. promoted_tweets comes closest
	// to converging on the SERVER — a repeated POST comes back
	// DUPLICATE_PROMOTABLE_ENTITY — but that code does not name the line item HOLDING the
	// tweet, so it is not proof the association this call wanted exists, and its call
	// site handles the duplicate explicitly rather than letting the loop swallow it.
	// Tweet authoring has neither form: no name to find it by and no idempotency key, so X
	// publishes a second tweet rather than refusing the repeat. A 429 can
	// be reported AT or AFTER the write is accepted, so the request layer's automatic
	// retry could publish two or three tweets under the LF handle before this function
	// ever returned. The 429 comes back as an *apiError, which createOutcomeAmbiguous
	// classifies as ambiguous, so the caller renders it UNCONFIRMED and tells the
	// operator to verify in X Ads Manager — a human check before a second publish,
	// which is the only safe form a retry of this call can take.
	return c.createRequest(ctx, "tweet", params, false /* NOT idempotent: a retry publishes a second tweet */)
}

// Run states an X campaign/line item can be toggled between. X calls this
// `entity_status`; ACTIVE is spelled ACTIVE on both entities (the create path uses
// PAUSED, the same vocabulary).
const (
	// StatusActive is the X entity_status that lets an entity serve.
	StatusActive = "ACTIVE"
	// StatusPaused is the X entity_status that stops an entity serving.
	StatusPaused = "PAUSED"
)

// IsOutcomeUnconfirmed reports whether err leaves the mutation's outcome AMBIGUOUS —
// X may have applied it despite the error, so the caller must VERIFY before retrying
// rather than assume "not applied". Exported so the dispatcher can classify across the
// package boundary (mirrors the reddit client's helper of the same name).
func IsOutcomeUnconfirmed(err error) bool {
	var u interface{ Unconfirmed() bool }
	if errors.As(err, &u) && u.Unconfirmed() {
		return true
	}
	return createOutcomeAmbiguous(err)
}

// partialCascadeError marks a cascade that PARTIALLY applied: an upstream entity was
// already changed before a downstream one failed. It reports Unconfirmed() so
// IsOutcomeUnconfirmed classifies it as verify-before-retry — a DEFINITE 4xx on the child
// is still an ambiguous OVERALL outcome, because the parent change did land. Mirrors the
// reddit client's type of the same name.
type partialCascadeError struct {
	// applied is the entity whose status DID change; stage is the one that then failed.
	applied string
	stage   string
	err     error
}

// applied names the entity that DID change before stage failed. Stating the wrong one
// misleads an operator reading the log about which half of the tree moved.
func (e *partialCascadeError) Error() string {
	return "twitter: " + e.applied + " status changed but the " + e.stage + " update failed (partially applied): " + e.err.Error()
}
func (e *partialCascadeError) Unwrap() error { return e.err }

// Unconfirmed marks the outcome as ambiguous-applied for IsOutcomeUnconfirmed.
func (e *partialCascadeError) Unconfirmed() bool { return true }

// updateEntityStatus PUTs a single entity's entity_status. Per the X Ads v12 contract
// (the same one createRequest documents) parameters go in the QUERY STRING, not a JSON
// body, and are folded into the OAuth signature base string.
func (c *Client) updateEntityStatus(ctx context.Context, path, status string) error {
	if err := c.pace(ctx); err != nil {
		return err
	}
	_, err := c.doRequest(ctx, http.MethodPut, path, map[string]string{"entity_status": status}, true /* idempotent: setting a status converges */)
	return err
}

// UpdateCampaignAndChildrenStatus toggles an X campaign and its line item between
// ACTIVE and PAUSED.
//
// SCOPE — campaign + line item ONLY; the promoted tweet is deliberately NOT touched.
// CreateCampaign creates the campaign and line item PAUSED but the promoted-tweet
// association is created ACTIVE by the API (that endpoint does not accept
// entity_status): the LINE ITEM is the delivery gate on X, so pausing it stops serving
// and re-activating it resumes serving without the association ever changing. Toggling
// the promoted tweet would be both unnecessary and (on activate) unable to make an
// otherwise-paused tree serve.
//
// ORDER mirrors the reddit cascade: on ACTIVATE, child FIRST then the campaign gate
// LAST, so nothing serves until the whole tree is ready; on PAUSE, the campaign gate
// FIRST so delivery stops immediately even if the line-item call then fails.
//
// Activating with an unknown line-item id is refused: the line item would stay PAUSED
// and nothing would serve, so reporting "active" would be a lie. Pausing needs no child
// id — pausing the campaign already stops delivery.
func (c *Client) UpdateCampaignAndChildrenStatus(ctx context.Context, campaignID, lineItemID, status string) error {
	if status != StatusActive && status != StatusPaused {
		return fmt.Errorf("twitter: unsupported entity_status %q (want %s or %s)", status, StatusActive, StatusPaused)
	}
	if strings.TrimSpace(campaignID) == "" {
		return fmt.Errorf("twitter: cannot update status: campaign id is empty")
	}

	// TRIM ONCE and use the trimmed value throughout. A whitespace-only line-item id means
	// "absent", and treating it as present below would reject a PAUSE at the path-injection
	// guard — contradicting the contract that pausing needs no child id, since the campaign
	// gate alone stops delivery. Mirrors the trim-then-validate order the sibling adapters use.
	campaignID = strings.TrimSpace(campaignID)
	lineItemID = strings.TrimSpace(lineItemID)
	if status == StatusActive && lineItemID == "" {
		return fmt.Errorf("twitter: cannot activate campaign %s: its line-item id must be known, so the tree cannot be made servable", campaignID)
	}
	// Same up-front path-injection guard the create path applies (see accountIDRe): the
	// account id interpolates into accountURL and the entity ids into the request path, so a
	// stored value carrying '/', '?', '#', or whitespace could redirect the signed PUT to a
	// DIFFERENT account or entity. Validate BEFORE any mutating call.
	if !accountIDRe.MatchString(c.account.AccountID) {
		return fmt.Errorf("twitter: account id %q contains characters that are not allowed in a request path", c.account.AccountID)
	}
	if !accountIDRe.MatchString(campaignID) {
		return fmt.Errorf("twitter: campaign id %q contains characters that are not allowed in a request path", campaignID)
	}
	if lineItemID != "" && !accountIDRe.MatchString(lineItemID) {
		return fmt.Errorf("twitter: line item id %q contains characters that are not allowed in a request path", lineItemID)
	}

	campaignPath := "campaigns/" + url.PathEscape(campaignID)
	lineItemPath := "line_items/" + url.PathEscape(lineItemID)

	if status == StatusActive {
		if err := c.updateEntityStatus(ctx, lineItemPath, status); err != nil {
			return fmt.Errorf("twitter: line item %s activate failed: %w", lineItemID, err)
		}
		if err := c.updateEntityStatus(ctx, campaignPath, status); err != nil {
			// The line item was already flipped to ACTIVE above, so the tree is partially
			// applied even on a DEFINITE 4xx here: report Unconfirmed so the caller verifies
			// rather than being told nothing changed.
			return &partialCascadeError{applied: "line item", stage: "campaign", err: err}
		}
		return nil
	}

	// PAUSE: campaign gate first — delivery stops even if the line-item call fails below.
	if err := c.updateEntityStatus(ctx, campaignPath, status); err != nil {
		return fmt.Errorf("twitter: campaign %s pause failed: %w", campaignID, err)
	}
	if lineItemID == "" { // already trimmed above; see the TRIM ONCE note
		return nil
	}
	if err := c.updateEntityStatus(ctx, lineItemPath, status); err != nil {
		// The campaign gate is ALREADY paused (delivery has stopped), so the cascade is
		// partially applied. Even a definite 4xx here must NOT be reported as "not modified":
		// the campaign genuinely changed on X. Unconfirmed → verify before retry.
		return &partialCascadeError{applied: "campaign", stage: "line item", err: err}
	}
	return nil
}
