// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/twitter"
)

// twitterCreds is the credential shape stored (encrypted) for an X/Twitter
// connection. X Ads uses OAuth1 — a 4-tuple of consumer + access key/secret pairs —
// unlike the single-bearer-token platforms.
//
// The campaignStatusCreatedDegraded status (set below when the promoted-tweet
// association is unconfirmed) is the SHARED constant defined in creds.go, used by
// every adapter that can return a partial success.

// twitterCreds mirrors TwitterAdsCredentials's field names (no json tags) — the
// persisted JSON keys are the Go field names (PascalCase), see redditCreds.
type twitterCreds struct {
	ConsumerKey       string
	ConsumerSecret    string
	AccessToken       string
	AccessTokenSecret string
}

// twitterConfig is the per-platform campaign config the caller passes for X in
// CreateCampaigns' Input.Config (delivered here as the Dispatch `config`). TweetID is
// the existing tweet to promote.
type twitterConfig struct {
	// BudgetAmount is in the ad ACCOUNT's currency, NOT USD — X serializes it as
	// daily_budget_amount_local_micro, which X interprets in the account's local
	// currency, and this service does no FX conversion (mirrors the meta config's
	// account-currency budget). The old `budgetUsd` name was misleading: a non-USD
	// account would treat "500" as 500 of its own currency, not $500.
	BudgetAmount float64 `json:"budgetAmount"`
	StartDate    string  `json:"startDate"` // YYYY-MM-DD
	EndDate      string  `json:"endDate"`   // YYYY-MM-DD
	TweetID      string  `json:"tweetId"`
	// TweetText, when TweetID is empty, authors a NEW promoted-only (nullcast) tweet
	// carrying the UTM'd registration URL, then promotes it — closing the manual-tweet
	// gap. An explicit TweetID always wins over TweetText; if both are set, TweetText
	// is ignored (a step records that). The authored tweet is ALWAYS nullcast — it
	// never posts to the public timeline.
	TweetText string `json:"tweetText"`
	// AsUserID pins which of the ad account's promotable users authors the tweet. When
	// empty, the client auto-resolves it (exactly one candidate) or refuses (zero or
	// several candidates) rather than guessing which LF handle publishes.
	AsUserID string `json:"asUserId"`
	// ImageAssetID references a creative asset stored for THIS brief (upload-creative-asset)
	// to attach to the AUTHORED tweet as its image. Requires tweetText and no tweetId; see
	// resolveTwitterImage (twitter_creative.go) and twitter/media.go.
	ImageAssetID string `json:"imageAssetId"`
	// Bidding is the optional per-campaign bidding choice (bidding.go). Omitted means automatic
	// (the line item bids AUTO, unchanged); manual creates a MAX bid charged per link click.
	Bidding *biddingConfig `json:"bidding,omitempty"`
	// GeoTargets (ISO 3166-1 alpha-2 country codes) and Languages (X language values) target the
	// new line item (#564, twitter_create_targeting.go). Behind TWITTER_CREATE_TARGETING_ENABLED;
	// omitted, the line item carries no criterion of that type, as before.
	GeoTargets []string `json:"geoTargets,omitempty"`
	Languages  []string `json:"languages,omitempty"`
	// Keywords (BROAD_KEYWORD) and InterestIDs (INTEREST, ids from GET
	// targeting_criteria/interests) target the new line item too (#564 gap 4), behind the same
	// TWITTER_CREATE_TARGETING_ENABLED flag.
	Keywords    []string `json:"keywords,omitempty"`
	InterestIDs []string `json:"interestIds,omitempty"`
	// ConversationTopics (CONVERSATION, values from GET targeting_criteria/conversations) target
	// the new line item too (#564 gap 8), behind the same TWITTER_CREATE_TARGETING_ENABLED flag.
	ConversationTopics []string `json:"conversationTopics,omitempty"`
	// Platforms (PLATFORM, values from GET targeting_criteria/platforms) narrow the new line item to
	// device platforms (#564 gap 9), behind the same TWITTER_CREATE_TARGETING_ENABLED flag. These
	// are X's device platforms (iOS, Android, desktop), not the request's ad platforms.
	Platforms []string `json:"platforms,omitempty"`
	// Devices (DEVICE, values from GET targeting_criteria/devices), AgeBucket (one AGE bucket such
	// as AGE_18_TO_34) and Gender (MALE or FEMALE, sent as X's GENDER 1 or 2) narrow the new line
	// item too (#564 gap 9), behind the same TWITTER_CREATE_TARGETING_ENABLED flag.
	Devices   []string `json:"devices,omitempty"`
	AgeBucket string   `json:"ageBucket,omitempty"`
	Gender    string   `json:"gender,omitempty"`
	// AudienceExpansion (BROAD, DEFINED or EXPANDED) is sent as the new line item's
	// audience_expansion (#564 gap 11, twitter_audience_expansion.go). Behind
	// TWITTER_AUDIENCE_EXPANSION_ENABLED; omitted, X applies no expansion, as before.
	AudienceExpansion string `json:"audienceExpansion,omitempty"`
	// Goal (WEBSITE_CONVERSIONS) and PrimaryWebEventTag (a web event tag id) are sent as the new
	// line item's goal and primary_web_event_tag (#564 gap 5, twitter_conversion_goal.go). Behind
	// TWITTER_WEBSITE_CONVERSIONS_ENABLED; omitted, X applies WEBSITE_CLICKS' default goal, as before.
	// A non-blank PrimaryWebEventTag is global_marketing_ops only (service.TwitterMarketingOpsInputs):
	// the tag belongs to the shared LF ad account. Goal names no account resource.
	Goal               string `json:"goal,omitempty"`
	PrimaryWebEventTag string `json:"primaryWebEventTag,omitempty"`
	// FollowerLookalikeUserIDs (numeric X user ids) become SIMILAR_TO_FOLLOWERS_OF_USER criteria on
	// the new line item (#564 gap 4c, twitter_follower_lookalikes.go). Behind
	// TWITTER_FOLLOWER_LOOKALIKES_ENABLED; shape-checked only, since X has no user lookup.
	FollowerLookalikeUserIDs []string `json:"followerLookalikeUserIds,omitempty"`
	// Variants author and promote one tweet per entry on the one line item (#564 gap 10,
	// twitter_tweet_variants.go): 1-5 entries, never with tweetId or tweetText. Behind
	// TWITTER_TWEET_VARIANTS_ENABLED.
	Variants []twitterTweetVariant `json:"variants,omitempty"`
	// Card is a website card (headline, the creative image or video, the UTM'd registration URL)
	// attached to the authored tweet(s) by card_uri (#564 gap 6, twitter_website_card.go). Behind
	// TWITTER_WEBSITE_CARD_ENABLED; needs imageAssetId or videoAssetId and an authored tweet.
	Card *twitterWebsiteCard `json:"card,omitempty"`
	// VideoAssetID references a stored MP4 creative asset (upload-creative-asset, video/mp4) to
	// upload as amplify_video and attach to the authored tweet(s) instead of an image (#564 gap 7,
	// twitter_video.go). Behind TWITTER_VIDEO_ENABLED; never with imageAssetId.
	VideoAssetID string `json:"videoAssetId,omitempty"`
	// CustomAudienceIDs and ExcludedCustomAudienceIDs are X custom audience ids to target and to
	// exclude on the new line item (#564 gap 3, twitter_custom_audiences.go). Behind
	// TWITTER_CUSTOM_AUDIENCES_ENABLED, and global_marketing_ops only
	// (service.TwitterMarketingOpsInputs): the audiences belong to the shared LF ad account.
	CustomAudienceIDs         []string `json:"customAudienceIds,omitempty"`
	ExcludedCustomAudienceIDs []string `json:"excludedCustomAudienceIds,omitempty"`
}

// twitterBidPlan resolves twitterConfig's bidding choice. Every X campaign here is WEBSITE_CLICKS,
// so manual bidding needs no objective check: the line item bids MAX, pay_by LINK_CLICK, the shape
// the bid lever accepts. X sets bids in micro-units, so the generic whole-micro rule is its
// precision rule; X publishes no fixed bid floor this service could check ahead of it.
func twitterBidPlan(cfg twitterConfig) (bidPlan, error) {
	const key = "twitterConfig"
	plan, err := resolveBidding(key, cfg.Bidding)
	if err != nil || !plan.manual() {
		return plan, err
	}
	// X documents that a line item's bid "should not exceed daily_budget_amount_local_micro ... of
	// the parent campaign"; the create path sends budgetAmount as that daily budget. Compared in
	// micro-units, as the client does, so the refusal is the synchronous 400 rather than a failed
	// line-item POST after the campaign exists (PR #332 review). A budget that is absent or not
	// positive is left to the client's own budget validation.
	if budget := math.Round(cfg.BudgetAmount * microsPerMajorUnit); budget > 0 && math.Round(plan.amount*microsPerMajorUnit) > budget {
		return bidPlan{}, biddingInvalid(key, "bidAmount %s exceeds the daily budget %s; X does not accept a line item bid above its campaign's budget", formatBid(plan.amount), formatBid(cfg.BudgetAmount))
	}
	return plan, nil
}

// PreflightCreate refuses, before the create job exists, a twitterConfig whose bidding cannot be
// created as asked. It never calls X, so every other outcome is ErrPreflightNotApplicable; a
// config that does not decode is left to Dispatch — except a wrong-typed `bidding`, refused here
// by checkBiddingShape.
func (d *TwitterDispatcher) PreflightCreate(ctx context.Context, _ string, _ model.Provider, config json.RawMessage) error {
	// A wrong-typed `bidding` is a synchronous 400 even though other type errors are not.
	if err := checkBiddingShape(config, "twitterConfig"); err != nil {
		return err
	}
	// A mistyped geoTargets / languages is a synchronous 400 too (#564).
	if err := checkTwitterTargetingShape(config); err != nil {
		return err
	}
	// And a mistyped customAudienceIds / excludedCustomAudienceIds (#564 gap 3).
	if err := checkTwitterCustomAudienceShape(config); err != nil {
		return err
	}
	// And a mistyped audienceExpansion (#564 gap 11).
	if err := checkTwitterAudienceExpansionShape(config); err != nil {
		return err
	}
	// And a mistyped goal / primaryWebEventTag (#564 gap 5).
	if err := checkTwitterConversionGoalShape(config); err != nil {
		return err
	}
	// And a mistyped followerLookalikeUserIds (#564 gap 4c).
	if err := checkTwitterFollowerLookalikesShape(config); err != nil {
		return err
	}
	// And a mis-shaped variants list (#564 gap 10).
	if err := checkTwitterTweetVariantsShape(config); err != nil {
		return err
	}
	// And a mis-shaped card (#564 gap 6).
	if err := checkTwitterWebsiteCardShape(config); err != nil {
		return err
	}
	// And a mistyped videoAssetId (#564 gap 7).
	if err := checkTwitterVideoShape(config); err != nil {
		return err
	}
	// BEST-EFFORT decode (PR #332 review): encoding/json fills every field it can and skips a
	// field with the wrong type, so an unrelated broken field (a string budget) must not let an
	// invalid bidding fail open into a 202. The bid plan runs on what decoded; a field that did
	// not decode is its zero value, which no plan rule reads as a refusal. The decode error itself
	// stays "not applicable" — only bidding is promised as a synchronous 400.
	var cfg twitterConfig
	_ = unmarshalPlatformConfig(config, "twitterConfig", &cfg)
	if _, err := twitterBidPlan(cfg); err != nil {
		return err
	}
	tgt, err := checkTwitterCreateTargeting(cfg)
	if err != nil {
		return err
	}
	if err := checkTwitterCustomAudiences(cfg); err != nil {
		return err
	}
	if tgt.lookalikes, err = checkTwitterFollowerLookalikes(cfg); err != nil {
		return err
	}
	if err := checkTwitterCreateCriteriaCount(tgt, cfg); err != nil {
		return err
	}
	if _, err := checkTwitterAudienceExpansion(cfg); err != nil {
		return err
	}
	if _, err := checkTwitterConversionGoal(cfg); err != nil {
		return err
	}
	variants, err := checkTwitterTweetVariants(cfg)
	if err != nil {
		return err
	}
	if err := checkTwitterComposedTweets(ctx, config, cfg, variants); err != nil {
		return err
	}
	if _, err := checkTwitterWebsiteCard(cfg); err != nil {
		return err
	}
	if _, err := checkTwitterVideo(cfg, tgt.count()+len(cfg.CustomAudienceIDs)+len(cfg.ExcludedCustomAudienceIDs)); err != nil {
		return err
	}
	return domain.ErrPreflightNotApplicable
}

// TwitterDispatcher creates X (Twitter) campaigns for the orchestrator.
type TwitterDispatcher struct {
	creds *credsSource
	// clients caches the built *twitter.Client per connection, as GoogleAdsDispatcher,
	// RedditDispatcher and MicrosoftDispatcher do. Entries are validated against the same
	// row id and version as the credential, so a rotated credential cannot be served
	// through a stale client.
	//
	// The benefit here is NOT a saved token exchange: X signs every request with stored
	// OAuth 1.0a credentials and mints nothing at construction, so unlike Google Ads and
	// Reddit there is no token round-trip to collapse. The WRITE PACER does not depend on
	// this cache: X enforces 1 write/sec per ACCOUNT, and every client built here shares its
	// account's pacer through the dispatcher's twitter.AccountPacers registry (appended to
	// opts in NewTwitterDispatcher), so two projects' clients for one account, or a client
	// replaced while a caller still holds its predecessor, still pace together.
	//
	// Sharing one instance across concurrent callers is safe for this client specifically:
	// every field is written once at construction, and the only post-construction state is
	// the account pacer's next-write instant, written under that pacer's mutex (see
	// twitter.Client's pace) and the account timezone cache under tzMu. No method stores
	// per-call state on the receiver.
	clients *clientCache
	opts    []twitter.Option
	// settingsNow is the settings readback's ReadAt clock; nil means the wall clock. A field only so
	// tests can pin it.
	settingsNow func() time.Time
	// audience bounds the stats jobs the audience read creates per ad account (cache,
	// singleflight, per-account slot); see twitterAudienceGuard. audienceNow is its clock; nil
	// means the wall clock. A field only so tests can pin it.
	audience    *twitterAudienceGuard
	audienceNow func() time.Time
	// statsLease makes this pod the single owner of X stats-job creation per ad account
	// (SetStatsJobLease). nil — no database, and the direct-construction tests — admits every
	// call: without a database there is nothing to coordinate replicas through.
	statsLease domain.StatsJobLease
	// creatives resolves twitterConfig.imageAssetId to image bytes; assets bounds the bytes
	// concurrent dispatches hold. Both bound by registerDispatchers (SetCreativeAssetRepo,
	// SetAssetReserver in twitter_creative.go); nil in direct-construction tests, where an
	// asset-referencing config is refused as "store not configured" and the reserver is a no-op.
	creatives creativeAssetReader
	assets    *AssetReserver
	// targetingLock serializes the positive keyword add (AddKeywordTargeting, #564 gap 12) per
	// line item, from the criteria read that decides ALREADY_PRESENT and the criteria cap through
	// the last POST: in-process by default, the Postgres advisory lock Reddit's whole-targeting
	// writes use once the container binds it (SetKeywordTargetingWriteLock), so replicas
	// serialize too. targetingCooldown is how long it is kept after an UNCONFIRMED POST
	// (domain.KeywordTargetingUnconfirmedCooldown); a field only so tests can shorten it.
	targetingLock     domain.KeywordTargetingWriteLock
	targetingCooldown time.Duration
}

// SetStatsJobLease binds the cross-pod stats-job lease the audience read and the account
// monitor's report submission must hold before creating X stats jobs. Call once, before serving.
func (d *TwitterDispatcher) SetStatsJobLease(l domain.StatsJobLease) { d.statsLease = l }

// ownStatsJobs refuses unless this pod holds the stats-job lease for accountID —
// domain.ErrStatsJobLeaseNotHeld when another pod owns it, domain.ErrStatsJobLeaseUnavailable
// when ownership could not be established. Called before anything that creates stats jobs, and before any request to X on
// those paths, so a non-owner pod never contacts X for them.
func (d *TwitterDispatcher) ownStatsJobs(ctx context.Context, accountID string) error {
	if d.statsLease == nil {
		return nil
	}
	return d.statsLease.Own(ctx, accountID)
}

// NewTwitterDispatcher builds the adapter from the connection repo + encryptor.
func NewTwitterDispatcher(repo connReader, enc domain.Encryptor, opts ...twitter.Option) *TwitterDispatcher {
	// ONE account-keyed pacer registry for every client this dispatcher builds, appended after
	// the caller's options: two projects whose connections point at one ad account then pace
	// (and reserve stats-job batches) against the same state. See twitter.AccountPacers.
	opts = append(opts[:len(opts):len(opts)], twitter.WithAccountPacers(twitter.NewAccountPacers()))
	d := &TwitterDispatcher{opts: opts}
	d.creds = newCredsSource(repo, enc)
	d.clients = newClientCache()
	d.audience = newTwitterAudienceGuard()
	d.targetingLock = newLocalTargetingLock(domain.KeywordTargetingLockWait)
	d.targetingCooldown = domain.KeywordTargetingUnconfirmedCooldown
	return d
}

// cachedTwitterClient returns the client for this connection, building it only when there is
// no live entry for the connection's current (row id, version).
//
// Every validation the callers perform still runs on every call against the FRESH row; only
// the construction is cached, so a connection that has gone inactive or lost its account id
// is refused by the caller exactly as before rather than being served a live client.
func (d *TwitterDispatcher) cachedTwitterClient(projectID string, platform model.Provider, res *resolved, creds twitterCreds, accountID, fundingID string) *twitter.Client {
	// ONE construction, called from both the cache closure and the fallback below, matching
	// the shape of cachedMicrosoftClient and of Reddit's equivalent, which is not a
	// cached*Client at all but resolveRedditClientWithCreds (reddit.go) -- it does the
	// resolve and the cached build in one function and returns the resolved alongside the
	// client. Written twice, the two copies can drift: a later AccountConfig change has to
	// be made in both, and the compiler cannot notice if it is not.
	build := func() *twitter.Client {
		return twitter.NewClient(
			twitter.Credentials{
				ConsumerKey:       creds.ConsumerKey,
				ConsumerSecret:    creds.ConsumerSecret,
				AccessToken:       creds.AccessToken,
				AccessTokenSecret: creds.AccessTokenSecret,
			},
			twitter.AccountConfig{AccountID: accountID, FundingInstrumentID: fundingID},
			d.opts...,
		)
	}
	key, connID, version := res.cacheIdentity(projectID, platform)
	built, err := d.clients.buildOnce(key, connID, version, func() (any, error) {
		return build(), nil
	})
	if err != nil {
		// Unreachable: the closure above never returns an error. Build directly rather than
		// propagating, so this helper keeps its total signature. Mirrors cachedMicrosoftClient,
		// the precedent for a cached-client helper that returns a bare client.
		return build()
	}
	client, isClient := built.(*twitter.Client)
	if !isClient {
		// Unreachable: this cache is written only by the closure above. Rebuild rather than
		// assert, so a future second writer cannot turn a type confusion into a panic.
		return build()
	}
	return client
}

// Dispatch implements service.PlatformDispatcher for X (Twitter).
func (d *TwitterDispatcher) Dispatch(ctx context.Context, brief *model.CampaignBrief, platform model.Provider, config json.RawMessage) (camp *model.Campaign, err error) {
	// The resolve step's error is already a preCreateError, so it passes through verbatim.
	res, err := d.creds.resolve(ctx, brief.ProjectID, platform)
	if err != nil {
		return nil, err // preCreateError
	}
	// Record WHICH ACCOUNT served this campaign on every exit that returns a row —
	// including the UNCONFIRMED/degraded paths that return a campaign alongside an error.
	// See stampProvenance for why this is a defer on the named return, not a per-return call.
	defer func() { res.stampProvenance(camp) }()
	// validateTwitterConnection is shared with ToggleStatus so a create and a toggle accept
	// EXACTLY the same connections. Its failures are wrapped with notCreated HERE (create-only
	// claim semantics the toggle path must not apply).
	creds, accountID, err := validateTwitterConnection(brief.ProjectID, res)
	if err != nil {
		return nil, notCreated(err)
	}
	// The funding instrument is required to CREATE a campaign but is never used by a status
	// toggle, so it is checked here rather than in the shared validator.
	fundingID := strings.TrimSpace(res.providerConfig["funding_instrument_id"])
	if fundingID == "" {
		return nil, notCreated(domain.PreflightRefusalf("twitter connection for project %s is missing funding instrument id", domain.CallerValue(brief.ProjectID)))
	}

	// A mistyped geoTargets / languages gets its own message rather than the generic decode error.
	if err := checkTwitterTargetingShape(config); err != nil {
		return nil, notCreated(err)
	}
	if err := checkTwitterCustomAudienceShape(config); err != nil {
		return nil, notCreated(err)
	}
	if err := checkTwitterAudienceExpansionShape(config); err != nil {
		return nil, notCreated(err)
	}
	if err := checkTwitterConversionGoalShape(config); err != nil {
		return nil, notCreated(err)
	}
	if err := checkTwitterFollowerLookalikesShape(config); err != nil {
		return nil, notCreated(err)
	}
	if err := checkTwitterTweetVariantsShape(config); err != nil {
		return nil, notCreated(err)
	}
	if err := checkTwitterWebsiteCardShape(config); err != nil {
		return nil, notCreated(err)
	}
	if err := checkTwitterVideoShape(config); err != nil {
		return nil, notCreated(err)
	}
	var cfg twitterConfig
	if err := unmarshalPlatformConfig(config, "twitterConfig", &cfg); err != nil {
		return nil, notCreated(err)
	}
	// The bidding choice, validated before any upstream call; recorded on every returned row.
	if err := checkBiddingShape(config, "twitterConfig"); err != nil {
		return nil, notCreated(err)
	}
	plan, err := twitterBidPlan(cfg)
	if err != nil {
		return nil, notCreated(err)
	}
	// The create-time targeting gate and rules (#564), again here: a job enqueued before the flag
	// was turned off, or by a caller that skipped preflight, must not reach X. (The shape check
	// runs before the decode above.)
	tgt, err := checkTwitterCreateTargeting(cfg)
	if err != nil {
		return nil, notCreated(err)
	}
	// Likewise the custom audience gate and id rules (#564 gap 3). The role check ran before the
	// job existed (service.TwitterMarketingOpsInputs) and is not repeated here.
	if err := checkTwitterCustomAudiences(cfg); err != nil {
		return nil, notCreated(err)
	}
	// And the follower look-alike gate and shape (#564 gap 4c), for the same reason.
	if tgt.lookalikes, err = checkTwitterFollowerLookalikes(cfg); err != nil {
		return nil, notCreated(err)
	}
	if err := checkTwitterCreateCriteriaCount(tgt, cfg); err != nil {
		return nil, notCreated(err)
	}
	// And the audience expansion gate and rule (#564 gap 11), for the same reason.
	audienceExpansion, err := checkTwitterAudienceExpansion(cfg)
	if err != nil {
		return nil, notCreated(err)
	}
	// And the conversion goal gate and rules (#564 gap 5), for the same reason.
	conversion, err := checkTwitterConversionGoal(cfg)
	if err != nil {
		return nil, notCreated(err)
	}
	// And the tweet variants gate and rules (#564 gap 10).
	variants, err := checkTwitterTweetVariants(cfg)
	if err != nil {
		return nil, notCreated(err)
	}
	// And the website card gate and rules (#564 gap 6).
	card, err := checkTwitterWebsiteCard(cfg)
	if err != nil {
		return nil, notCreated(err)
	}
	// And the video gate and rules (#564 gap 7).
	videoAssetID, err := checkTwitterVideo(cfg, tgt.count()+len(cfg.CustomAudienceIDs)+len(cfg.ExcludedCustomAudienceIDs))
	if err != nil {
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
	bf, err := decodeBriefFields(brief)
	if err != nil {
		return nil, notCreated(err)
	}

	// The PUBLISHING IDENTITY comes from the connection, not from caller JSON — the same
	// rule linkedin's org_id follows, and for a sharper reason here.
	//
	// AsUserID names which handle a nullcast tweet is authored UNDER. The client's
	// resolvePromotableUser confirms the id is promotable by this ad account, which is a
	// different question: on the shared LF system connection every LF handle is promotable
	// by the same account, so a project supplying another project's handle passes that
	// check and publishes as them. That is a confused deputy — the caller names the
	// identity, the service supplies the authority.
	//
	// So when the connection declares as_user_id, it WINS: a caller value must match it,
	// and a caller that sends none inherits it rather than falling through to an
	// auto-resolve that could land on a different handle. When the connection declares
	// none, behaviour is unchanged — and the gap that leaves is narrow, because the
	// client already refuses to guess when several candidates exist and the caller pinned
	// nothing. Seeding as_user_id on the shared connection is what closes it for real.
	//
	// The check is GATED on authoring actually happening. as_user_id authorizes ONE act —
	// publishing a tweet under a handle — and an explicit tweetId wins over tweetText, so
	// on that path no tweet is authored, no promotable user is resolved, and this value is
	// never read. Run unconditionally, it refused a promote-an-existing-tweet request over
	// a field nothing would have used, which is also what docs/api-catalog.md promises
	// ("only meaningful with tweetText"). It is the same treatment the client already gives
	// an unused TweetText: a malformed but ignored field must not fail an otherwise-valid
	// campaign.
	//
	// The gate decides WHETHER AN AUTHORIZATION CHECK RUNS, so it has to agree with the
	// client's authoring condition on every input, not merely on the inputs a test happens
	// to pass. The way it first failed to is worth keeping: it read `cfg.TweetID == ""`
	// against a client that TRIMS (`in.TweetID = strings.TrimSpace(in.TweetID)`, client.go,
	// before the emptiness test the gate was copied from), so a tweetId of "  " was
	// non-empty HERE and empty THERE — the gate skipped the check and the client authored
	// anyway, auto-resolving a promotable user while the connection's declared identity was
	// neither inherited nor enforced. A whitespace string is the cheapest possible input to
	// a field an attacker controls.
	//
	// Both sides now read the SAME normalized value: tweetID is trimmed once here and is
	// what goes into CampaignInput, so the client's own trim is idempotent and the two
	// conditions cannot disagree about emptiness. Normalizing once and passing it on is the
	// fix; restating TrimSpace at the gate would only have moved the next drift one edit
	// further out.
	tweetID := strings.TrimSpace(cfg.TweetID)
	var asUserID string
	// Variants (#564 gap 10) author tweets too, so they need the same authorization; they are
	// never combined with a tweetId (checkTwitterTweetVariants).
	if tweetID == "" && (strings.TrimSpace(cfg.TweetText) != "" || len(variants) > 0) {
		asUserID, err = authorizedTwitterAsUserID(brief.ProjectID, res, cfg.AsUserID)
		if err != nil {
			return nil, notCreated(err)
		}
	}

	// hsToken is a documented TOP-LEVEL config envelope field (docs/api-catalog.md);
	// a request-supplied token takes precedence over the brief blobs so it drives the
	// promoted-tweet utm_campaign instead of being silently ignored (matches the other
	// dispatchers via the shared envelopeHSToken helper).
	hsToken, err := requestHSToken(config, bf)
	if err != nil {
		return nil, notCreated(err) // a wrong-typed hsToken is a caller error (pre-create)
	}

	// The creative image is resolved BEFORE the client is built or X contacted: every refusal
	// here is a pre-create caller/wiring error. The reservation is held until CreateCampaign
	// has uploaded the bytes.
	image, releaseImage, err := d.resolveTwitterImage(ctx, brief, cfg, tweetID, len(variants) > 0)
	if err != nil {
		return nil, notCreated(err)
	}
	defer releaseImage()
	// The creative video (#564 gap 7), likewise before any X request.
	video, releaseVideo, err := d.resolveTwitterVideo(ctx, brief, videoAssetID)
	if err != nil {
		return nil, notCreated(err)
	}
	defer releaseVideo()

	stageToken, tacticToken := model.DispatchLabels(ctx).NameTokens()
	// The destination fields come from the helper the synchronous preflight composes the tweet
	// text with (checkTwitterComposedTweets), so the two build the same destination URL.
	dest := twitterTweetDestination(brief, bf, hsToken)
	in := twitter.CampaignInput{
		EventName:       dest.EventName,
		EventSlug:       dest.EventSlug,
		Project:         dest.Project,
		RegistrationURL: dest.RegistrationURL,
		HSToken:         dest.HSToken,
		BudgetUsd:       cfg.BudgetAmount, // account-currency amount (client field name is legacy)
		StartDate:       cfg.StartDate,
		EndDate:         cfg.EndDate,
		TweetID:         tweetID, // normalized above; the gate and the client must agree on empty
		TweetText:       cfg.TweetText,
		AsUserID:        asUserID,
		Image:           image,
		MaxBid:          plan.amount,

		// The name labels of the CLAIMED row (multi-campaign cs-4): its stored funnel stage and
		// tactic (model.DispatchLabels) and its slot version, never the request's. Slot 2 on gets
		// a "#<n>" token, so it never shares slot 1's name — and so the client's by-name reuse
		// lookup never binds it to slot 1's campaign. The name's Region and Objective segments are
		// the inputs taken from the request: since #728 the region of GeoTargets' first listed
		// country, and since #731 the word for the conversion goal (below), so a retry composes the
		// same name only while both are unchanged. A campaign named with the other goal word, or
		// an earlier one named Global, or Awareness without the edition year, is still reused (the
		// client's name fallbacks).
		StageToken: stageToken,
		Tactic:     tacticToken,
		SlotToken:  model.SlotNameToken(model.DispatchSlotVersion(ctx)),
		// The edition year joins the name's Event segment when the event name has none (#731),
		// read from the stored brief so a retry composes the same name.
		EditionYear: briefEditionYear(brief),

		GeoTargets:  tgt.geo,
		Languages:   tgt.langs,
		Keywords:    tgt.keywords,
		InterestIDs: tgt.interests,

		ConversationTopics: tgt.topics,
		Platforms:          tgt.platforms,
		Devices:            tgt.devices,
		AgeBucket:          tgt.ageBucket,
		Gender:             tgt.gender,

		AudienceExpansion: audienceExpansion,

		Goal:               conversion.goal,
		PrimaryWebEventTag: conversion.tag,

		FollowerLookalikeUserIDs: tgt.lookalikes,

		TweetVariants: variants,
		WebsiteCard:   card,
		Video:         video,

		CustomAudienceIDs:         cfg.CustomAudienceIDs,
		ExcludedCustomAudienceIDs: cfg.ExcludedCustomAudienceIDs,
	}

	// Built through the client cache, so concurrent dispatches for this account share ONE
	// client and therefore ONE write pacer — which is what keeps the aggregate write rate
	// inside X's 1/sec budget. See cachedTwitterClient.
	client := d.cachedTwitterClient(brief.ProjectID, platform, res, creds, accountID, fundingID)

	// Same claim contract as the other adapters: a client (nil, err) means nothing was
	// (or may have been) created → notCreated releases the claim; a non-nil partial
	// result + err (ambiguous create / mid-flow) is handed back with the upstream id so
	// the orchestrator retains the claim and records the recoverable orphan.
	// Release the claim ONLY when result==nil. An ambiguous create (or 2xx-no-id)
	// returns a non-nil name-only partial whose CampaignID is empty but still means
	// "may exist" — gating on an empty CampaignID would wrongly release the claim.
	result, cerr := client.CreateCampaign(ctx, in)
	if cerr != nil {
		if result == nil {
			return nil, notCreated(fmt.Errorf("twitter campaign creation failed before any upstream create: %w", cerr))
		}
		werr := fmt.Errorf("twitter campaign creation UNCONFIRMED: %w", cerr)
		if errors.Is(cerr, twitter.ErrCreateTargetingIncomplete) {
			// The campaign and line item exist and only the create-time targeting (#564) did
			// not finish: say so in the job message, by token rather than the error's text.
			// The specifics (applied count, failed criterion) are in the partial's Steps.
			werr = withCreateOutcome(werr, domain.CreateOutcomeCampaignCreatedSetupIncomplete)
		}
		return campaignFromTwitter(ctx, result, cfg), werr
	}
	// A nil-error success is DEGRADED — persisted as `created_degraded`, not clean
	// `created` — in any of these shapes, all of which mean the campaign exists but is
	// not fully/correctly wired to THIS request:
	//   1. a non-empty PromotedTweetWarning — the promoted-tweet association was
	//      attempted but failed or is unconfirmed; OR
	//   2. an empty PromotedTweetID — no tweet was attached at all (the documented
	//      manual-tweet workflow when neither tweetId nor tweetText is supplied, a
	//      requested tweetText that failed/was unconfirmed to author, or a silent
	//      2xx-no-id association); OR
	//   3. Reused — the client REUSED an existing campaign and/or line item by name and
	//      did NOT apply this request's budget/config/flight-dates, so it may be serving
	//      under a different budget or an already-ENABLED line item with different dates
	//      (an authoritative reconcile is the orchestrator's job, LFXV2-2665).
	// All are SUPPORTED (we must NOT reject them), but they are not an unqualified
	// `created`, so we make them VISIBLE for reconciliation. We do NOT return an error:
	// the campaign IS created, so failing the job would mislead and be unrecoverable by
	// retry anyway (idempotency short-circuits a re-dispatch). Details are in Result/Steps.
	bidApplied = result.BidApplied
	camp = campaignFromTwitter(ctx, result, cfg)
	if strings.TrimSpace(result.PromotedTweetWarning) != "" || strings.TrimSpace(result.PromotedTweetID) == "" || result.Reused {
		camp.Status = campaignStatusCreatedDegraded
	}
	return camp, nil
}

// campaignFromTwitter maps the client result to the persistence model.
func campaignFromTwitter(ctx context.Context, r *twitter.CampaignResult, cfg twitterConfig) *model.Campaign {
	c := &model.Campaign{
		PlatformCampaignID: r.CampaignID,
		CampaignName:       r.CampaignName,
		Status:             campaignStatusCreated,
	}
	// Persist the budget/schedule/config the caller supplied. BudgetAmount is a daily
	// cap in the account currency (X has no lifetime-budget flag on this path).
	// ConfigSnapshot captures the validated config.
	//
	// TweetText goes through sanitizeSnapshotText first, exactly as reddit.go does for
	// its PostURL/ImageURL: config_snapshot is persisted UNENCRYPTED, and tweetText is
	// the one field in this config that is operator-authored prose carrying a link. A
	// registration URL pasted from a logged-in browser brings its query with it, and
	// that query is what the snapshot would otherwise keep forever. The copy sent to X
	// is untouched — only the stored copy is stripped.
	snapshot := cfg
	snapshot.TweetText = sanitizeSnapshotText(cfg.TweetText)
	// Keywords (#564 gap 4) are caller free text bound for the same column, so they are reduced
	// the same way (sanitizeSnapshotTexts reallocates, leaving the list sent to X untouched).
	snapshot.Keywords = sanitizeSnapshotTexts(cfg.Keywords)
	// The card headline (#564 gap 6) is operator text bound for the same column.
	if cfg.Card != nil {
		snapshot.Card = &twitterWebsiteCard{Headline: sanitizeSnapshotText(cfg.Card.Headline)}
	}
	// Variant copy (#564 gap 10) is the same operator prose as tweetText, reduced the same way, in
	// a fresh slice so the variants sent to X are untouched.
	if cfg.Variants != nil {
		snapshot.Variants = make([]twitterTweetVariant, len(cfg.Variants))
		for i, v := range cfg.Variants {
			snapshot.Variants[i] = twitterTweetVariant{TweetText: sanitizeSnapshotText(v.TweetText)}
		}
	}
	applyCampaignConfig(ctx, c, cfg.BudgetAmount, false, cfg.StartDate, cfg.EndDate, snapshot)
	if raw, err := json.Marshal(r); err != nil {
		// A marshal failure should be near-impossible for this plain struct, but do NOT
		// swallow it: on the created_degraded / UNCONFIRMED paths Result is the main
		// carrier of the Steps, warnings, and the Reused reuse/config-drift signal, so a
		// silently-empty Result loses reconciliation data when it matters most. Log it
		// (the row is still persisted with its id/status). Mirrors the linkedin/meta
		// adapters.
		slog.WarnContext(ctx, "failed to marshal twitter campaign result blob (Result left empty)",
			"campaign_id", c.PlatformCampaignID, "error", err)
	} else {
		c.Result = raw
	}
	return c
}

// validateTwitterConnection checks a resolved connection is usable and returns the decoded
// credentials + account id. Shared by Dispatch and ToggleStatus so a create and a toggle
// accept EXACTLY the same connections; each caller applies its own error wrapping (Dispatch
// wraps with notCreated for claim semantics, the toggle path does not). The funding
// instrument is NOT checked here — it is a create-only field a toggle never uses.
//
// Every defect below is tagged for its AUDIENCE here, at the point of detection, following
// validateGoogleAdsCredentials. Untagged, all four fell to each handler's default arm and
// answered 503 — "the platform did not respond" about a platform that was never contacted,
// with a remedy (retry) that no amount of waiting can satisfy, since only a human editing
// the connection can fix it. The 409 arm at internal/service/brief.go is the correct answer.
// Tagging HERE rather than in each caller is what keeps Dispatch and ToggleStatus from
// having to agree about it; the named return plus defer means a return site added later
// cannot forget to re-attribute the error to the LF system row.
// authorizedTwitterAsUserID decides which promotable user a nullcast tweet is authored
// under, given the connection's declared identity and the caller's requested one.
//
// The connection is authoritative when it declares one. `resolvePromotableUser` in the
// client answers "is this id promotable by this ad account", which on the SHARED LF system
// connection is true of every LF handle — so it cannot answer "may THIS project publish as
// that handle", and nothing else was asking. This is that check.
//
// Neither id appears in the returned error. Promotable-user ids in persisted error text is
// a defect this branch has already fixed once (see the round-9 log entry); the operator
// remedy is to correct the request or the connection, and naming the connection's own
// identity back to a caller who guessed wrong would confirm the guess.
func authorizedTwitterAsUserID(projectID string, res *resolved, requested string) (string, error) {
	configured := strings.TrimSpace(res.providerConfig["as_user_id"])
	requested = strings.TrimSpace(requested)
	if configured == "" {
		// No declared identity: unchanged behaviour. The client still refuses to guess
		// between several promotable candidates when requested is empty.
		return requested, nil
	}
	if requested != "" && requested != configured {
		return "", fmt.Errorf("twitter connection for project %s does not authorize the requested asUserId; the connection pins which handle authors its tweets, so omit asUserId or have the connection updated", projectID)
	}
	return configured, nil
}

func validateTwitterConnection(projectID string, res *resolved) (creds twitterCreds, accountID string, err error) {
	defer func() { err = res.systemScoped(err) }()
	if res.status != model.StatusActive {
		return creds, "", fmt.Errorf("%w: %w: twitter connection for project %s is %s, not active",
			domain.ErrConnectionNotUsable, domain.ErrConnectionInactive, projectID, res.status)
	}
	if err := json.Unmarshal(res.plaintext, &creds); err != nil {
		// The unmarshal error is DROPPED, not wrapped: it is derived from the DECRYPTED
		// credential blob and encoding/json quotes its input. Full rationale on
		// validateGoogleAdsCredentials, which this follows.
		return creds, "", fmt.Errorf("%w: %w: twitter credentials for project %s are not valid JSON",
			domain.ErrConnectionNotUsable, domain.ErrCredentialsUndecodable, projectID)
	}
	if creds.ConsumerKey == "" || creds.ConsumerSecret == "" || creds.AccessToken == "" || creds.AccessTokenSecret == "" {
		return creds, "", fmt.Errorf("%w: %w: twitter credentials are incomplete (need consumerKey, consumerSecret, accessToken, accessTokenSecret)",
			domain.ErrConnectionNotUsable, domain.ErrCredentialsIncomplete)
	}
	accountID = strings.TrimSpace(res.accountID)
	if accountID == "" {
		// BOTH sentinels: ErrConnectionNotUsable decides the HTTP status, ErrAccountNotSelected
		// names the reason for the log line's fixed vocabulary (unusableConnectionReason).
		return creds, "", fmt.Errorf("%w: %w: twitter connection for project %s has no account id",
			domain.ErrConnectionNotUsable, domain.ErrAccountNotSelected, projectID)
	}
	return creds, accountID, nil
}

// resolveTwitterClient resolves + validates the project's connection and builds an X Ads
// client for the TOGGLE and METRICS paths (see validateTwitterConnection for the shared rules).
//
// Both callers operate on an ALREADY-CREATED campaign, so it resolves via resolveExisting,
// which follows the account the campaign was CREATED under (twitterCreationAccountID) — the
// project's, or the LF system one when the forced-system flag governed its creation.
// verifyTwitterAccountMatch would refuse a campaign addressed under any other account.
func (d *TwitterDispatcher) resolveTwitterClient(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign) (*twitter.Client, error) {
	client, _, err := d.resolveTwitterClientWithRes(ctx, projectID, platform, campaign)
	return client, err
}

// resolveTwitterClientWithRes is resolveTwitterClient that also hands back the resolved
// connection, for the one caller (WriteBudget) that must attribute a defect it discovers AFTER
// resolution — a connection account id the client cannot address — to the row that served it
// (res.systemScoped), exactly as resolveRedditClientWithCreds lets the Reddit budget writer do.
func (d *TwitterDispatcher) resolveTwitterClientWithRes(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign) (*twitter.Client, *resolved, error) {
	res, err := d.creds.resolveExisting(ctx, projectID, platform, twitterCreationAccountID(campaign))
	if err != nil {
		return nil, nil, err
	}
	creds, accountID, err := validateTwitterConnection(projectID, res)
	if err != nil {
		return nil, nil, err
	}
	// FundingInstrumentID is populated for consistency with the create path, but is INERT
	// on the toggle path: UpdateCampaignAndChildrenStatus only PUTs entity_status on
	// entities that already exist, so the field never reaches the wire here. It is
	// deliberately NOT required by validateTwitterConnection for the same reason —
	// demanding a create-time field would refuse an otherwise-valid pause.
	//
	// Shares the create path's cache entry: same (project, provider, row id, version) key and
	// the same AccountConfig, so a toggle and a dispatch for one connection reuse ONE client
	// and one write pacer rather than pacing independently against the same account budget.
	return d.cachedTwitterClient(projectID, platform, res, creds, accountID,
		strings.TrimSpace(res.providerConfig["funding_instrument_id"])), res, nil
}

// twitterRunStatus maps the service's run-state vocabulary to X's entity_status.
func twitterRunStatus(status string) (string, error) {
	switch status {
	case model.CampaignRunActive:
		return twitter.StatusActive, nil
	case model.CampaignRunPaused:
		return twitter.StatusPaused, nil
	default:
		return "", fmt.Errorf("unsupported campaign run status %q (want %q or %q)", status, model.CampaignRunActive, model.CampaignRunPaused)
	}
}

// twitterChildIDs pulls the line-item id out of the persisted result blob.
//
// The blob is campaignFromTwitter's json.Marshal of an untagged twitter.CampaignResult, so
// the key is the Go field name "LineItemID" (the reddit blob uses lowerCamel — the shapes
// differ per platform). Casing itself is forgiving (encoding/json matches keys
// case-insensitively), but a renamed or nested field would silently yield "" and turn every
// ACTIVATE into a spurious not-provisioned 409, so the shape is pinned by a round-trip test.
func twitterChildIDs(campaign *model.Campaign) (lineItemID string) {
	if campaign == nil || len(campaign.Result) == 0 {
		return ""
	}
	var blob struct {
		LineItemID string `json:"LineItemID"`
	}
	if err := json.Unmarshal(campaign.Result, &blob); err != nil {
		return ""
	}
	return blob.LineItemID
}

// twitterCreationAccountID reports the ad account the campaign was CREATED under, or "" when
// the persisted result blob does not record it.
//
// The blob is campaignFromTwitter's json.Marshal of an UNTAGGED twitter.CampaignResult, so the
// key is the Go field name "AccountID" — the same convention twitterChildIDs follows for
// "LineItemID", and pinned by the same round-trip test.
//
// Unlike the google-ads, microsoft, linkedin and meta siblings there is NO recoverable
// fallback: twitter.CampaignResult's TwitterURL is the bare ads-manager constant
// ("https://ads.x.com") and has never carried an account id, so a row written before the
// explicit AccountID field existed records no provenance anywhere and cannot be checked. Such
// a row is waved through as "unknown"; only a re-dispatch can give it a provenance.
//
// An EMPTY return means "unknown, proceed": absence must not become a new failure signal for
// pre-existing rows, so only a present-AND-different id is treated as a mismatch by callers.
func twitterCreationAccountID(campaign *model.Campaign) string {
	if campaign == nil || len(campaign.Result) == 0 {
		return ""
	}
	var blob struct {
		// PascalCase deliberately: the blob is an UNTAGGED marshal, so the persisted key is
		// the Go field name. See the docblock above before "correcting" this to accountId.
		AccountID string `json:"AccountID"`
	}
	if err := json.Unmarshal(campaign.Result, &blob); err != nil {
		return ""
	}
	return strings.TrimSpace(blob.AccountID)
}

// verifyTwitterAccountMatch refuses an operation on a campaign that was created under a
// DIFFERENT ad account than the project's current connection resolves to.
//
// X Ads campaign ids are unique only WITHIN an ad account — every endpoint this client calls is
// account-scoped, whether by the nested /accounts/{account_id}/... form the mutating calls use
// or the /stats/accounts/{account_id} form the metrics read uses — and a connection can be
// re-pointed
// between create and a later read/toggle. Without this check the stored PlatformCampaignID is
// addressed against the NEW account, where it either matches nothing — rendered on the read
// path as a campaign with genuinely zero activity — or collides with an unrelated campaign,
// whose numbers become this campaign's measurement or whose delivery is changed by the toggle.
//
// Shared by ReadMetrics and ToggleStatus so the two cannot drift, and returns
// domain.ErrCampaignAccountMismatch exactly as the google-ads and microsoft adapters do.
func verifyTwitterAccountMatch(op string, campaign *model.Campaign, client *twitter.Client) error {
	created := twitterCreationAccountID(campaign)
	current := strings.TrimSpace(client.AccountID())
	// Neither unknown is a mismatch. An absent CREATED id is the pre-existing-row case. An
	// empty CURRENT id cannot prove anything either — "not selected" is an absence, not a
	// different account, and reporting one would render as "resolves to account " with an
	// empty name. validateTwitterConnection already refuses an account-less connection with
	// ErrAccountNotSelected, so this arm is unreachable today; it is stated rather than relied
	// upon so the guard stays correct if that precondition is ever relaxed, as it is on meta.
	if created == "" || current == "" || created == current {
		return nil
	}
	return fmt.Errorf("%s: campaign %s was created under x ads account %s but the project's current connection resolves to account %s: %w",
		op, campaign.PlatformCampaignID, created, current, domain.ErrCampaignAccountMismatch)
}

// ToggleStatus implements service.StatusToggler for X (Twitter) Ads.
//
// Scope is the campaign + line item; the promoted tweet is intentionally untouched (see
// twitter.UpdateCampaignAndChildrenStatus — the line item is X's delivery gate and the
// association is always ACTIVE). ACTIVATE requires a known line-item id, since activating
// the campaign alone would leave the line item PAUSED and nothing serving while the row
// claimed "active"; that refusal is ErrCampaignNotProvisioned so the service maps it to a
// 409 state error without ever calling X. Pausing needs no child id.
func (d *TwitterDispatcher) ToggleStatus(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, status string) error {
	twitterStatus, err := twitterRunStatus(status)
	if err != nil {
		return err
	}
	client, err := d.resolveTwitterClient(ctx, projectID, platform, campaign)
	if err != nil {
		return err
	}
	// Provenance BEFORE the provisioning guard below, deliberately. A campaign id is unique
	// only within an ad account, so a connection re-pointed since create would address an
	// unrelated campaign — and this path CHANGES delivery, so a collision pauses or activates
	// something this project does not own. "This row's line item is not known" is only a
	// meaningful answer once the row is known to belong to the resolved account: on a
	// re-pointed connection the persisted line-item id describes a campaign in a DIFFERENT
	// account, so answering 409-not-provisioned there would explain the wrong campaign.
	// Ordering the two the other way makes a foreign-account ACTIVATE report a missing line
	// item instead of the mismatch — the trap microsoft.go records at the same seam.
	if err := verifyTwitterAccountMatch("toggle x ads campaign status", campaign, client); err != nil {
		return err
	}
	lineItemID := twitterChildIDs(campaign)
	if twitterStatus == twitter.StatusActive && strings.TrimSpace(lineItemID) == "" {
		return fmt.Errorf("%w: twitter campaign %s cannot be activated because its line item is not known, so nothing would serve — either it was never provisioned, or the campaign was ADOPTED, which records no serving resources and leaves un-pausing to X Ads Manager", domain.ErrCampaignNotProvisioned, campaign.PlatformCampaignID)
	}
	if uerr := client.UpdateCampaignAndChildrenStatus(ctx, campaign.PlatformCampaignID, lineItemID, twitterStatus); uerr != nil {
		// An ambiguous outcome (transport/5xx/mutating-3xx/mutating-429) may have applied
		// upstream, so report "verify before retry" rather than a flat "not applied".
		if twitter.IsOutcomeUnconfirmed(uerr) {
			return &unconfirmedToggleError{err: uerr}
		}
		return uerr
	}
	return nil
}

// twitterMetricsWindow maps the platform-agnostic model.MetricsWindow vocabulary to X Ads'
// own MetricsWindow literals. X Ads supports YESTERDAY, TODAY, and LAST_7_DAYS (the stats
// endpoint caps queryable date ranges at 7 days per request); every other foundation window
// (LAST_14_DAYS, LAST_30_DAYS, THIS_MONTH, LAST_MONTH) is not representable and returns
// twitter.ErrUnsupportedWindow rather than being silently approximated (no averaging,
// truncation, or extrapolation).
func twitterMetricsWindow(w model.MetricsWindow) (twitter.MetricsWindow, error) {
	switch w {
	case model.MetricsWindowYesterday:
		return twitter.WindowYesterday, nil
	case model.MetricsWindowToday:
		return twitter.WindowToday, nil
	case model.MetricsWindowLast7Days:
		return twitter.WindowLast7Days, nil
	default:
		return "", fmt.Errorf("%w: %w: %q (X Ads only supports yesterday, today, and last_7_days)", domain.ErrMetricsWindowUnsupported, twitter.ErrUnsupportedWindow, w)
	}
}

// ReadMetrics implements service.MetricsReader for X (Twitter) Ads. It resolves
// the same connection ToggleStatus does and reads the campaign's live metrics,
// mapping the foundation's platform-agnostic window to X Ads' own vocabulary via
// twitterMetricsWindow.
//
// Note: X Ads API caps queryable date ranges at 7 days per request. Windows longer
// than 7 days are NOT supported — no averaging, no truncation, no extrapolation.
func (d *TwitterDispatcher) ReadMetrics(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, window model.MetricsWindow) (*model.CampaignMetrics, error) {
	xWindow, err := twitterMetricsWindow(window)
	if err != nil {
		return nil, err
	}
	client, err := d.resolveTwitterClient(ctx, projectID, platform, campaign)
	if err != nil {
		return nil, err
	}
	// Prove the persisted campaign belongs to the account this read is scoped to.
	// resolveTwitterClient returns the project's CURRENT connection, which can have been
	// re-pointed since create; the stats endpoint is account-scoped as
	// /stats/accounts/{account_id} (a trailing segment, not the nested form the mutating calls
	// use), so reading the stored campaign id under a different account yields either a false
	// "no data" or ANOTHER campaign's numbers presented as this campaign's measurement.
	if err := verifyTwitterAccountMatch("read x ads campaign metrics", campaign, client); err != nil {
		return nil, err
	}
	m, err := client.GetCampaignMetrics(ctx, campaign.PlatformCampaignID, xWindow)
	if err != nil {
		return nil, err
	}
	return &model.CampaignMetrics{
		CampaignID:  m.CampaignID,
		Window:      window,
		Impressions: m.Impressions,
		Clicks:      m.Clicks,
		CostMicros:  m.CostMicros,
		Ctr:         m.Ctr,
		// Conversions is deliberately LEFT NIL. X has no single conversions metric to read:
		// its analytics endpoint splits them across per-event-type metrics
		// (conversion_purchases, conversion_sign_ups, conversion_site_visits, …), each a JSON
		// OBJECT carrying counts and sale amounts rather than a scalar, and only under the
		// WEB_CONVERSION / MOBILE_CONVERSION metric groups this client does not request.
		// Totalling those would require picking which event types count as conversions —
		// the same per-advertiser decision the Meta adapter declines to make.
	}, nil
}

// ListAccounts discovers the X Ads accounts reachable via the project's stored, encrypted
// connection credential, returning the alphanumeric account handle the connection's
// account_id takes verbatim, plus a display label.
//
// It satisfies the service-side AccountLister interface, which Orchestrator.ReadAccounts
// type-asserts on the dispatcher for the requested platform.
//
// It deliberately does NOT require an account id. Discovery exists to answer "which ad
// account should this connection use?", so demanding one would make the endpoint reachable
// only by connections that no longer need it — the account-less connection it is meant to
// rescue is exactly the one it would refuse. The Meta, LinkedIn and Microsoft discovery
// paths draw the same distinction.
//
// It shares validateTwitterConnection with Dispatch and ToggleStatus rather than repeating
// its status / decode / completeness rules, tolerating exactly ONE of its outcomes:
// ErrAccountNotSelected, the state this endpoint serves. Every other sentinel propagates
// intact, so the endpoint's 400-vs-503 mapping stays pinned to the same sentinels the
// dispatch path answers with, and a credential rejected at dispatch cannot be accepted here
// — which would make a discovery endpoint actively misleading rather than merely permissive.
//
// X is the strongest form of that guarantee available, and it is worth stating precisely
// because it differs by provider: validateTwitterConnection is called by Dispatch ITSELF
// (not only by the toggle and metrics paths), so discovery and create genuinely cannot
// diverge. That matches Microsoft and LinkedIn; LinkedIn's Dispatch validated inline until
// it joined resolveLinkedInCredentials, and drifted once in practice while it did.
//
// The funding instrument is NOT required. It is a create-only field that
// validateTwitterConnection already declines to check, and an account-less connection has
// no reason to have chosen one yet — requiring it would refuse the very connection this
// endpoint exists to complete.
func (d *TwitterDispatcher) ListAccounts(ctx context.Context, projectID string, platform model.Provider) ([]model.AccessibleAccount, error) {
	res, err := d.creds.resolve(ctx, projectID, platform)
	if err != nil {
		return nil, err
	}
	creds, _, verr := validateTwitterConnection(projectID, res)
	if verr != nil && !errors.Is(verr, domain.ErrAccountNotSelected) {
		return nil, res.systemScoped(verr)
	}
	// AccountConfig is left ZERO. ListAdAccounts asks what the CREDENTIAL reaches, so
	// naming an account would narrow the response to a subset of the question — the same
	// reason meta's, linkedin's and microsoft's discovery clients carry a zero account
	// config. Empty means "discover them", which is the question being asked.
	//
	// **This zero is a convention here, not an enforced invariant, and the difference is
	// recorded because a mutation SURVIVED it.** Populating AccountID on this call changes
	// nothing observable today: twitter.ListAdAccounts builds its URL from baseURL and
	// apiVersion only and never reads AccountConfig, so no test can distinguish the two —
	// and the mutation that passes the stored id here compiles and passes the whole suite.
	// That is a real gap, not a test defect, and weakening the mutation to "fix" it would
	// only hide it. What DOES bind is one layer down, where
	// TestListAdAccounts_RequestsTheCollectionNotTheConfiguredAccount asserts the outbound
	// path and query against a client built WITH an account id — so the moment the client
	// starts consulting AccountConfig, that test fails. This zero therefore protects
	// against a future client change, and the client-side request assertion is what
	// protects against the scoping bug itself. LinkedIn's discovery path carries the same
	// shape and the same caveat.
	client := twitter.NewClient(
		twitter.Credentials{
			ConsumerKey:       creds.ConsumerKey,
			ConsumerSecret:    creds.ConsumerSecret,
			AccessToken:       creds.AccessToken,
			AccessTokenSecret: creds.AccessTokenSecret,
		},
		twitter.AccountConfig{},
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
		accounts = append(accounts, model.AccessibleAccount{ID: a.ID, Label: twitterAccountLabel(a)})
	}
	return accounts, nil
}

// ProbeConnection verifies the project's stored X Ads connection against X itself: it signs a
// read of the configured ad account with the stored OAuth1 credentials.
//
// It satisfies the service-side ConnectionProber interface, type-asserted by
// Orchestrator.ProbeConnection for the connection-test endpoint. Read-only: it creates,
// changes and deletes nothing.
//
// d.creds.resolveOwned, never d.creds.resolve — see GoogleAdsDispatcher.ProbeConnection for
// the shared rationale. Note this is a DIFFERENT resolver from ListAccounts a few lines above,
// which keeps the forced-system entry point because discovery answers "what could this project
// use?"; a connection test answers "is THIS project's connection good?", and borrowing the
// shared LF system row to answer it would report a connection the project does not have as
// healthy.
//
// Unlike ListAccounts the client is built WITH the account id, deliberately: that call asks
// what the credential reaches, while this one asks whether the credential reaches the account
// the connection is configured for, and twitter.Client.VerifyAccount addresses the account
// root through AccountConfig. Addressing it directly rather than enumerating and checking
// membership is the same choice Reddit's probe makes, for the same reason — it proves the
// account this connection will actually dispatch to is reachable.
//
// ErrAccountNotSelected becomes the probe path's confirmed verdict rather than propagating —
// see RedditDispatcher.ProbeConnection for why a connection test answers that state with a
// failed test rather than a setup prompt.
func (d *TwitterDispatcher) ProbeConnection(ctx context.Context, projectID string, platform model.Provider) error {
	subject := probeSubject{platform: platform}
	res, err := d.creds.resolveOwned(ctx, projectID, platform)
	if err != nil {
		return err
	}
	creds, accountID, verr := validateTwitterConnection(projectID, res)
	if verr != nil {
		if errors.Is(verr, domain.ErrAccountNotSelected) {
			return subject.noAccountConfigured()
		}
		return res.systemScoped(verr)
	}
	subject.accountID = accountID
	client := twitter.NewClient(
		twitter.Credentials{
			ConsumerKey:       creds.ConsumerKey,
			ConsumerSecret:    creds.ConsumerSecret,
			AccessToken:       creds.AccessToken,
			AccessTokenSecret: creds.AccessTokenSecret,
		},
		// FundingInstrumentID is deliberately omitted: it is a create-only field, and a
		// connection test that demanded one would refuse a connection that can be tested.
		twitter.AccountConfig{AccountID: accountID},
		d.opts...,
	)
	if perr := client.VerifyAccount(ctx); perr != nil {
		// The client's own pre-send guard, for an accountID this dispatcher has already
		// proved non-empty — so it is unreachable today and answered anyway, because the
		// alternative if it ever becomes reachable is the inconclusive default reporting X as
		// unreachable for a connection that names no account to reach.
		if errors.Is(perr, twitter.ErrAccountNotConfigured) {
			return subject.noAccountConfigured()
		}
		// The other pre-send guard, and this one IS reachable: validateTwitterConnection proves
		// the id non-empty, not that it can address an account-scoped path. Answered here rather
		// than by either predicate for the reason the Reddit sibling is: the rejection arm would
		// blame a credential X never saw, and the inconclusive default would blame X's
		// availability for an id no X request can address.
		if errors.Is(perr, twitter.ErrInvalidAccountID) {
			return subject.accountIDNotUsable()
		}
		// A 404 on the account resource: these OAuth1 credentials were accepted, the account
		// was not found. Answered before probeClass because it is a confirmed failure neither
		// standard predicate can state correctly. ProbeCredentialRejected used to claim it,
		// which read as "x ads rejected the stored credential" and sent the operator to
		// re-authorise credentials X had just honoured. Dropping it from that predicate without
		// this arm is no better in a different way: it then matches NEITHER predicate, which is
		// the service-defect arm — a typed 500 paging us about an account id the operator needs
		// to repoint. The remedy is the account id, and only this verdict says so.
		if twitter.ProbeAccountUnreachable(perr) {
			return subject.accountNotReachable()
		}
		return subject.probeClass(perr, twitter.ProbeCredentialRejected, twitter.ProbeInconclusive, twitter.ProbeNotSent)
	}
	return nil
}

// twitterAccountLabel builds the string a picker shows for one X Ads account.
//
// It never returns "" for an account carrying any identifying information: Name may be
// empty on a real account, so it falls back to the id — a blank row in a picker is
// unpickable, and the id is what actually gets stored.
//
// Unusable accounts are LABELLED, not filtered — the same discipline the other discovery
// paths use. Dropping them would answer "your credential reaches no accounts" about an
// account sitting right there; returning them unmarked is worse still, because an account
// under review or rejected then looks exactly as selectable as an accepted one and the
// refusal arrives later at dispatch, with no way back to this list.
//
// ApprovalLabel renders only a KNOWN-BAD approval_status and returns "" for an accepted,
// absent or unrecognised one, so an unexpected value is never labelled as a defect — X
// publishes no complete enum for the field. The `deleted` flag is labelled separately
// because it is a different question that X answers with its own field.
//
// The timezone is rendered into the name the way linkedInAccountLabel renders Currency, and
// for the same reason: X reports campaign schedules and daily budget resets against the
// account's timezone, so two otherwise identically-named accounts differing only by timezone
// are genuinely different choices and a picker that hides it makes them indistinguishable. It
// is a PROPERTY of the account, not a defect, so it joins the name rather than the notes —
// notes are reserved for reasons an account may not be usable.
//
// The TrimSpace calls are defence-in-depth, not the only trim: ListAdAccounts already trims
// both Name and Timezone as it decodes, so no value arriving from the client can be untrimmed
// and neither call here is independently revert-binding. They guard hand-constructed
// AdAccount values — this function takes the struct, not a response body, so a caller can
// build one directly — and keep the empty-name fallback keyed on the same notion of "empty"
// the client uses. Do not read a test that exercises whitespace here as covering the client's
// trim; that path is pinned in internal/platform/twitter/accounts_test.go.
func twitterAccountLabel(a twitter.AdAccount) string {
	name := strings.TrimSpace(a.Name)
	if name == "" {
		name = a.ID
	}
	if tz := strings.TrimSpace(a.Timezone); tz != "" {
		name += " [" + tz + "]"
	}
	var notes []string
	if s := a.ApprovalLabel(); s != "" {
		notes = append(notes, s)
	}
	if a.Deleted {
		notes = append(notes, "deleted")
	}
	if len(notes) == 0 {
		return name
	}
	return name + " — " + strings.Join(notes, ", ")
}
