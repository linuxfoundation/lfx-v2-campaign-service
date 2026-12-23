// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/linkedin"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// campaignStatusGroupCreated marks a LinkedIn dispatch where the campaign GROUP was
// created but the CAMPAIGN was not — a recoverable orphan whose group id lives in
// Result. Distinct from campaignStatusCreated so the degraded state is visible, and
// PlatformCampaignID is left empty so the orchestrator's idempotency fast path does NOT
// treat it as a completed campaign (it keys reuse on a real id + terminal status). The
// retained claim then blocks a blind re-dispatch; actual recovery awaits the planned
// reconciliation/single-flight support (LFXV2-2665). See campaignFromLinkedIn.
const campaignStatusGroupCreated = "group_created"

// campaignStatusUnconfirmed marks a LinkedIn dispatch where NEITHER the campaign nor
// its group was confirmed created — a group-ambiguous partial returns both
// CampaignID == "" and CampaignGroupID == "". Distinct from campaignStatusCreated so
// the object is never falsely labelled "created" when nothing was confirmed; the
// claim is retained by the caller and Result carries the reconcile blob.
const campaignStatusUnconfirmed = "unconfirmed"

// linkedinCreds mirrors LinkedinAdsCredentials's field name (no json tag) — the
// persisted JSON key is the Go field name (AccessToken), see redditCreds. LinkedIn
// authenticates with a single OAuth2 bearer access token.
type linkedinCreds struct {
	AccessToken string

	// The fields below are OPTIONAL and support token refresh. LinkedIn issues
	// programmatic refresh tokens only to approved Marketing Developer Platform
	// partners, so a connection may legitimately carry AccessToken alone; when these
	// are absent the client stays bearer-only and behaves exactly as before.
	RefreshToken          string
	ClientID              string
	ClientSecret          string
	AccessTokenExpiresAt  time.Time
	RefreshTokenExpiresAt time.Time
}

// linkedinConnectionLabel names the connection an operator must reconnect. It
// prefers the connection's friendly Label column and falls back to naming the LF
// system row explicitly when the credentials came from that fallback — one expired
// system token disables LinkedIn for every project without its own connection, and
// "the LinkedIn connection" would send each of those operators looking at a row
// they do not own. Never carries credential material.
func linkedinConnectionLabel(res *resolved) string {
	if res == nil {
		return "the LinkedIn connection"
	}
	if res.fromSystem {
		if l := strings.TrimSpace(res.label); l != "" {
			return "the LF system LinkedIn connection (" + l + ")"
		}
		return "the LF system LinkedIn connection"
	}
	if l := strings.TrimSpace(res.label); l != "" {
		return "the LinkedIn connection " + strconv.Quote(l)
	}
	return "the LinkedIn connection"
}

// linkedinExpiry re-tags a linkedin.ErrCredentialsExpired as the connection-defect
// pair the service layer already classifies: ErrConnectionNotUsable decides the HTTP
// status (a NON-retryable 4xx, never a 503 or an opaque 500) while
// ErrCredentialsExpired carries the machine-readable reason. Without this a token
// that simply aged out reaches the caller as a generic upstream failure whose cause
// is visible only in a server log.
//
// It re-tags two further permanent token-exchange faults, each onto its own reason
// sentinel: an invalid APPLICATION credential (linkedin.ErrApplicationCredentialsInvalid
// — LinkedIn's `invalid_client`/`unauthorized_client`) and a token REQUEST LinkedIn refused on
// protocol grounds (linkedin.ErrTokenRequestRejected — `invalid_request`,
// `unsupported_grant_type`, `invalid_scope`). All three are permanent and none may reach the
// retryable 503 arm, which is why one helper covers them; only the REMEDY differs — the
// member re-authorizes, the operator edits the connection, or we fix the service.
//
// The STATUS sentinel is NOT the same for all three, and that is deliberate. The first two
// are connection-path defects a human outside this codebase repairs, so they take
// domain.ErrConnectionNotUsable and its caller-fault 4xx. The third is OURS: it takes
// domain.ErrServiceDefect and a 5xx, because every ErrConnectionNotUsable consumer answers
// "repair your connection", which for a malformed request this service built is a remedy
// that provably cannot work.
//
// A no-op for every other error, so call sites can apply it unconditionally. The
// client's message already names the connection; no credential material is added.
func linkedinExpiry(err error) error {
	switch {
	case err == nil:
		return err
	case errors.Is(err, linkedin.ErrTokenRequestRejected):
		// Checked FIRST. This arm means LinkedIn never evaluated either stored credential,
		// so both credential remedies below are wrong for it: one sends a member through a
		// re-authorization and the other sends an operator to audit their client_id, and
		// neither can make a malformed refresh request well-formed.
		//
		// domain.ErrServiceDefect, NOT domain.ErrConnectionNotUsable — and that difference is
		// the whole point of the arm. Every consumer of ErrConnectionNotUsable answers a
		// caller-fault status (409 "repair the connection" on metrics and toggle, 400 "the
		// stored connection cannot be used as configured" on discovery), so wrapping it here
		// guaranteed the exact remedy this sentinel was created to retire: an operator sent
		// to audit a configuration that is correct. The reason token reached only the log.
		//
		// The reason sentinel still travels ALONGSIDE, so unusableConnectionReason keeps
		// reporting token_request_rejected; only the status axis changed.
		return fmt.Errorf("%w: %w: %w", domain.ErrServiceDefect, domain.ErrTokenRequestRejected, err)
	case errors.Is(err, linkedin.ErrApplicationCredentialsInvalid):
		// Checked BEFORE the expiry arm. The two sentinels are disjoint today, but if an
		// error ever carried both, the operator-actionable reading is the one that must win:
		// telling someone to re-authorize a connection whose app credentials are wrong is a
		// remedy that cannot work.
		return fmt.Errorf("%w: %w: %w", domain.ErrConnectionNotUsable, domain.ErrApplicationCredentialsInvalid, err)
	case errors.Is(err, linkedin.ErrCredentialsExpired):
		return fmt.Errorf("%w: %w: %w", domain.ErrConnectionNotUsable, domain.ErrCredentialsExpired, err)
	default:
		return err
	}
}

// linkedinConnectionDefect reports whether err is a PERMANENT connection-path defect that
// linkedinExpiry re-tags — an expired member credential, a rejected application credential,
// or a token request LinkedIn refused on protocol grounds.
//
// It must list every sentinel linkedinExpiry handles. A sentinel added there and missed here
// is re-tagged correctly and then never reached, which is the exact shape of the
// `invalid_client` bug described below.
//
// The call sites guard on this rather than on ErrCredentialsExpired alone. Guarding on the
// expiry sentinel is what stranded `invalid_client` on the generic arm: linkedinExpiry would
// have classified it correctly, but the `if` in front of it never let it through.
func linkedinConnectionDefect(err error) bool {
	return errors.Is(err, linkedin.ErrCredentialsExpired) ||
		errors.Is(err, linkedin.ErrApplicationCredentialsInvalid) ||
		errors.Is(err, linkedin.ErrTokenRequestRejected)
}

// linkedinCredentials maps the decrypted stored credentials onto the client's
// injected Credentials, including the connection label used to name the connection
// in an expiry error. The label is operator-set metadata and never secret.
// connID is the connection ROW id (resolved.connID). It carries no credential material and is
// never logged; the client uses it solely to dedupe the near-expiry warning per connection.
// Passing it is what makes that dedupe correct — the label is optional and the OAuth client id
// is shared across connections, so neither can tell two connections apart.
func linkedinCredentials(creds linkedinCreds, connLabel, connID string) linkedin.Credentials {
	return linkedin.Credentials{
		AccessToken:           creds.AccessToken,
		AccessTokenExpiresAt:  creds.AccessTokenExpiresAt,
		RefreshToken:          creds.RefreshToken,
		RefreshTokenExpiresAt: creds.RefreshTokenExpiresAt,
		ClientID:              creds.ClientID,
		ClientSecret:          creds.ClientSecret,
		ConnectionName:        connLabel,
		ConnectionID:          connID,
	}
}

// linkedinConnID returns the connection row id, or "" when the resolution produced none.
func linkedinConnID(res *resolved) string {
	if res == nil {
		return ""
	}
	return res.connID
}

// linkedinConfig is the per-platform campaign config the caller passes for LinkedIn
// in CreateCampaigns' Input.Config (delivered here as the Dispatch `config`). The
// brief supplies event identity; the connection supplies account/org; this supplies
// the LinkedIn-specific campaign shape. RuntimeConfig fields that aren't persisted on
// the connection (targeting profiles, employer exclusions, extra accounts) may be
// supplied here for the client to resolve TargetingProfile against.
type linkedinConfig struct {
	BudgetUSD      float64 `json:"budgetUsd"`
	LifetimeBudget bool    `json:"lifetimeBudget"`
	// DailyCapUSD is the optional daily spending cap beside a lifetime budget (#584). A pointer so
	// an explicit 0 is refused rather than read as "no cap". See linkedinDailyCap.
	DailyCapUSD        *float64                          `json:"dailyCapUsd,omitempty"`
	StartDate          string                            `json:"startDate"` // YYYY-MM-DD
	EndDate            string                            `json:"endDate"`   // YYYY-MM-DD
	GeoTargets         []linkedin.GeoTarget              `json:"geoTargets"`
	TargetingProfile   string                            `json:"targetingProfile"`
	Variants           []linkedin.CreativeVariant        `json:"variants"`
	AdAccountID        string                            `json:"adAccountId"`
	TargetingProfiles  []linkedin.TargetingProfileConfig `json:"targetingProfiles"`
	EmployerExclusions []string                          `json:"employerExclusions"`
	// Bidding is the optional per-campaign bidding choice (bidding.go). Omitted means automatic:
	// a WEBSITE_VISIT campaign bidding MAX_CLICK, or WEBSITE_CONVERSION bidding MAX_CONVERSION
	// under objective "conversions" (#582). Manual is WEBSITE_CONVERSION + a manual CPC.
	// Automatic may carry targetAmount (#674), sent as unitCost behind
	// LINKEDIN_ADS_TARGET_COST_ENABLED; see linkedinTargetAmount.
	Bidding *biddingConfig `json:"bidding,omitempty"`
	// Targeting is the caller's own targetingCriteria (#552), behind
	// LINKEDIN_ADS_TARGETING_ENABLED. Set, it replaces TargetingProfile and the hard-coded
	// job functions and seniority exclusions. See linkedin.Targeting.
	Targeting *linkedin.Targeting `json:"targeting,omitempty"`
	// LocationFacet is the facet geoTargets are sent under (#837): omitted or "locations" (a
	// member's recent or permanent location, the default) or "profileLocations" (permanent
	// location only). See linkedinLocationFacet.
	LocationFacet string `json:"locationFacet,omitempty"`
	// Conversions are conversion rule ids associated with the campaign once it exists (#552),
	// behind LINKEDIN_ADS_CONVERSIONS_ENABLED. See linkedin.ValidateConversions.
	Conversions []string `json:"conversions,omitempty"`
	// Format selects the campaign format (#586): omitted or "single_image" is the
	// SPONSORED_UPDATES campaign built from Variants; "text", behind
	// LINKEDIN_ADS_TEXT_ADS_ENABLED, is a TEXT_AD campaign built from TextAds; "carousel", behind
	// LINKEDIN_ADS_CAROUSEL_ENABLED (#665), is a CAROUSEL campaign built from CarouselCards;
	// "document", behind LINKEDIN_ADS_DOCUMENT_ENABLED (#665), is a document ad built from
	// DocumentAssetID; "boost" (#673), behind LINKEDIN_ADS_BOOST_POST_ENABLED, is a
	// SPONSORED_UPDATES campaign whose one creative sponsors BoostPost. Dispatch stores "text",
	// "carousel", "document", "boost" or nothing (the default). See linkedinFormat.
	Format string `json:"format,omitempty"`
	// TextAds are the Text Ad creatives of a "text" create (#586); refused with any other format.
	TextAds []linkedin.TextAd `json:"textAds,omitempty"`
	// CarouselCards and CarouselIntroText are a "carousel" create's cards and post commentary
	// (#665), behind LINKEDIN_ADS_CAROUSEL_ENABLED; refused with any other format. See
	// linkedinFormat.
	CarouselCards     []linkedin.CarouselCard `json:"carouselCards,omitempty"`
	CarouselIntroText string                  `json:"carouselIntroText,omitempty"`
	// DocumentAssetID, DocumentTitle and DocumentIntroText are a "document" create's stored PDF,
	// its title and the post commentary (#665), behind LINKEDIN_ADS_DOCUMENT_ENABLED; refused with
	// any other format. See linkedinDocumentFormat.
	DocumentAssetID   string `json:"documentAssetId,omitempty"`
	DocumentTitle     string `json:"documentTitle,omitempty"`
	DocumentIntroText string `json:"documentIntroText,omitempty"`
	// BoostPost is the existing organization post a "boost" create sponsors (#673), behind
	// LINKEDIN_ADS_BOOST_POST_ENABLED: exactly urn:li:share:<id> or urn:li:ugcPost:<id>. Refused
	// with any other format, and a "boost" create takes no variants. See linkedinBoostFormat.
	BoostPost string `json:"boostPost,omitempty"`
	// Objective is the campaign's optimisation goal (#582): "traffic" or "conversions", exactly, or
	// "lead_generation" (#664: LEAD_GENERATION / MAX_LEAD, automatic only, requires LeadGenForm).
	// Omitted, the bidding strategy decides as before (automatic → WEBSITE_VISIT / MAX_CLICK,
	// manual → WEBSITE_CONVERSION / NONE). "conversions" with automatic bidding creates
	// WEBSITE_CONVERSION / MAX_CONVERSION and requires Conversions; "traffic" with a manual bid
	// creates WEBSITE_VISIT / NONE / CPC behind LINKEDIN_ADS_TRAFFIC_MANUAL_BID_ENABLED (#675). See
	// linkedinObjective. With format "document" (#665) omitted is ENGAGEMENT / MAX_REACH,
	// "lead_generation" is the only other value accepted, and a manual bid is refused (see
	// linkedinDocumentFormat).
	Objective string `json:"objective,omitempty"`
	// AwarenessGoal is the Brand awareness goal (#983), "reach" or "impressions", required with
	// objective "brand_awareness" and refused with any other, behind
	// LINKEDIN_ADS_BRAND_AWARENESS_ENABLED. See linkedinBrandAwarenessObjective.
	AwarenessGoal string `json:"awarenessGoal,omitempty"`
	// ManualCostType, CostCapUSD and LeadOptimization are the bidding options of #1014, all behind
	// LINKEDIN_ADS_BID_OPTIONS_ENABLED; see linkedinBidOptions.
	ManualCostType   string   `json:"manualCostType,omitempty"`
	CostCapUSD       *float64 `json:"costCapUsd,omitempty"`
	LeadOptimization string   `json:"leadOptimization,omitempty"`
	// JobFunctions replace the default job functions in the profile's jobFunctions clause
	// (#585). Not read with Targeting. See linkedin.ValidateJobFunctions.
	JobFunctions []string `json:"jobFunctions,omitempty"`
	// AudienceExpansionEnabled and OffsiteDeliveryEnabled are the campaign's Audience Expansion
	// and LinkedIn Audience Network choices (#667), behind LINKEDIN_ADS_DELIVERY_OPTIONS_ENABLED.
	// Omitted, the create sends offsiteDeliveryEnabled false and no audienceExpansionEnabled. See
	// linkedinDeliveryOptions.
	AudienceExpansionEnabled *bool `json:"audienceExpansionEnabled,omitempty"`
	OffsiteDeliveryEnabled   *bool `json:"offsiteDeliveryEnabled,omitempty"`
	// CreativeSelection is the campaign's creative rotation (#963), "OPTIMIZED" or "ROUND_ROBIN",
	// behind LINKEDIN_ADS_CREATIVE_ROTATION_ENABLED. Omitted, none is sent and LinkedIn applies its
	// default. See linkedinCreativeSelection.
	CreativeSelection string `json:"creativeSelection,omitempty"`
	// LeadGenForm is the Lead Gen Form (an id, or urn:li:adForm:<id>) a "lead_generation" create's
	// creatives open, and LeadGenCallToAction their button label (#664), behind
	// LINKEDIN_ADS_LEAD_GEN_ENABLED. See linkedinLeadGen.
	LeadGenForm         string `json:"leadGenForm,omitempty"`
	LeadGenCallToAction string `json:"leadGenCallToAction,omitempty"`
	// CampaignGroupID names an existing campaign group of the ad account the campaign is created in
	// (#1066), instead of the event's own, behind LINKEDIN_ADS_CAMPAIGN_GROUP_SELECTION_ENABLED.
	// Dispatch stores the bare id. See linkedinCampaignGroupID.
	CampaignGroupID string `json:"campaignGroupId,omitempty"`
}

// checkJobFunctionsShape refuses a linkedInConfig.jobFunctions that is not a JSON array of
// strings (#585), explicit null included. The best-effort pre-flight decode leaves a wrong-typed
// value nil, which reads as "use the default", so without this a caller sending "urn:li:function:4"
// would get the default three silently. Anything it cannot attribute to jobFunctions is left to
// the ordinary decode.
func checkJobFunctionsShape(config json.RawMessage) error {
	const msg = "linkedInConfig.jobFunctions must be an array of job function URN strings, e.g. [\"urn:li:function:8\"]"
	return checkStringArrayShape(config, "jobFunctions", msg, msg)
}

// linkedinJobFunctions checks linkedInConfig.jobFunctions before any job or request: refused
// with targeting, which brings its own clauses and would leave it unread, and refused when
// linkedin.ValidateJobFunctions refuses it. Returns the de-duplicated copy, nil for the default.
func linkedinJobFunctions(cfg linkedinConfig) ([]string, error) {
	if cfg.JobFunctions == nil {
		return nil, nil
	}
	if cfg.Targeting != nil {
		return nil, domain.WrapPreflightRefusal(fmt.Errorf("%w: linkedInConfig.jobFunctions is not read with linkedInConfig.targeting; put the job functions in a targeting clause instead", domain.ErrCreateConfigInvalid))
	}
	fns, err := linkedin.ValidateJobFunctions(cfg.JobFunctions)
	if err != nil {
		return nil, domain.WrapPreflightRefusal(fmt.Errorf("%w: %w", domain.ErrCreateConfigInvalid, err))
	}
	return fns, nil
}

// linkedinConversionsEnabled reports whether this deployment opted in to
// linkedInConfig.conversions (#552). Read per call so it flips without a rebuild. Off by default:
// the Campaign Conversions PUT has not been exercised against a live LinkedIn account.
func linkedinConversionsEnabled() bool {
	return os.Getenv(constants.EnvLinkedInAdsConversionsEnabled) == "true"
}

// checkAdAccountIDShape refuses a linkedInConfig.adAccountId that is present but not a JSON string
// (#581): a number, object, array or boolean. PreflightCreate decodes the config best-effort, and
// encoding/json skips a wrong-typed field, so without this `"adAccountId": 500928401` would decode
// to "" and skip the account check: the request would get a job and a 202, and Dispatch would then
// fail it in the strict decode. An explicit null decodes to "" without error and reads as omitted
// (the connection's account), as a null employerExclusions does. Keys match case-insensitively, as
// encoding/json does; anything it cannot attribute to adAccountId is left to the ordinary decode.
func checkAdAccountIDShape(config json.RawMessage) error {
	var envelope map[string]json.RawMessage
	if json.Unmarshal(config, &envelope) != nil {
		return nil
	}
	var platformCfg map[string]json.RawMessage
	if json.Unmarshal(envelope["linkedInConfig"], &platformCfg) != nil {
		return nil
	}
	for k, raw := range platformCfg {
		if !strings.EqualFold(k, "adAccountId") || isJSONNull(raw) {
			continue
		}
		var str string
		if json.Unmarshal(raw, &str) != nil {
			return domain.WrapPreflightRefusal(fmt.Errorf("%w: linkedInConfig.adAccountId: must be a string holding the bare LinkedIn account number, e.g. \"500928401\"; omit it for the connection's account", domain.ErrCreateConfigInvalid))
		}
	}
	return nil
}

// checkConversionsShape refuses a linkedInConfig.conversions that is not a JSON array of strings
// (#552), explicit null included. encoding/json decodes a number entry into a []string as "" and the best-effort
// pre-flight decode keeps going, so without this a caller sending [104012] would be told "" is
// not an id. Anything it cannot attribute to `conversions` is left to the ordinary decode.
func checkConversionsShape(config json.RawMessage) error {
	return checkStringArrayShape(config, "conversions",
		"linkedInConfig.conversions must be an array of conversion rule id strings, e.g. [\"104012\"]",
		"linkedInConfig.conversions entries must be strings, e.g. [\"104012\"]")
}

// checkStringArrayShape refuses a linkedInConfig.<field> that is not a JSON array of strings,
// with notArray for a null or non-array value and notString for a non-string entry, each as an
// ErrCreateConfigInvalid pre-flight refusal. The key is matched case-insensitively, as
// encoding/json does. Anything it cannot attribute to the field is left to the ordinary decode.
func checkStringArrayShape(config json.RawMessage, field, notArray, notString string) error {
	var envelope map[string]json.RawMessage
	if json.Unmarshal(config, &envelope) != nil {
		return nil
	}
	var platformCfg map[string]json.RawMessage
	if json.Unmarshal(envelope["linkedInConfig"], &platformCfg) != nil {
		return nil
	}
	for k, raw := range platformCfg {
		if !strings.EqualFold(k, field) {
			continue
		}
		var entries []json.RawMessage
		// An explicit null decodes to a nil slice without error, which would read as "omitted";
		// it is refused instead, as a non-array is.
		if isJSONNull(raw) || json.Unmarshal(raw, &entries) != nil {
			return domain.WrapPreflightRefusal(fmt.Errorf("%w: %s", domain.ErrCreateConfigInvalid, notArray))
		}
		for _, e := range entries {
			var str string
			if json.Unmarshal(e, &str) != nil {
				return domain.WrapPreflightRefusal(fmt.Errorf("%w: %s", domain.ErrCreateConfigInvalid, notString))
			}
		}
	}
	return nil
}

// linkedinConversions checks linkedInConfig.conversions before any job or request: refused while
// the deployment gate is off, and refused when linkedin.ValidateConversions refuses it. Both are
// ErrCreateConfigInvalid pre-flight refusals, so PreflightCreate answers them with a synchronous
// 400 and Dispatch fails the job with the same sentence. Returns the de-duplicated copy.
func linkedinConversions(cfg linkedinConfig) ([]string, error) {
	if cfg.Conversions == nil {
		return nil, nil
	}
	if !linkedinConversionsEnabled() {
		return nil, domain.WrapPreflightRefusal(fmt.Errorf("%w: linkedInConfig.conversions is disabled on this deployment (%s is not \"true\"); omit it, or ask an operator to set %s to \"true\"",
			domain.ErrCreateConfigInvalid, constants.EnvLinkedInAdsConversionsEnabled, constants.EnvLinkedInAdsConversionsEnabled))
	}
	ids, err := linkedin.ValidateConversions(cfg.Conversions)
	if err != nil {
		return nil, domain.WrapPreflightRefusal(fmt.Errorf("%w: linkedInConfig.conversions: %w", domain.ErrCreateConfigInvalid, err))
	}
	return ids, nil
}

// The linkedInConfig.objective spellings (#582), exactly — the Reddit and Meta configs' words for
// the same two goals — and "engagement" (#836), LinkedIn's Engagement objective for image, video
// and carousel creates.
const (
	linkedinObjectiveTraffic     = "traffic"
	linkedinObjectiveConversions = "conversions"
	linkedinObjectiveEngagement  = "engagement"
)

// linkedinTrafficManualBidEnabled reports whether this deployment opted in to
// linkedInConfig.objective "traffic" with a manual bid (#675). Read per call so it flips without a
// rebuild. Off by default: no WEBSITE_VISIT campaign with a manual CPC has been created by this
// service on a live account yet.
func linkedinTrafficManualBidEnabled() bool {
	return os.Getenv(constants.EnvLinkedInAdsTrafficManualBidEnabled) == "true"
}

// linkedinTargetingEnabled reports whether this deployment opted in to linkedInConfig.targeting
// (#552). Read per call so it flips without a rebuild. Off by default: no targeting shape has
// been exercised against a live LinkedIn account, and a wrong guess fails after the campaign
// group exists.
func linkedinTargetingEnabled() bool {
	return os.Getenv(constants.EnvLinkedInAdsTargetingEnabled) == "true"
}

// checkTargetingShape refuses a linkedInConfig.targeting whose JSON shape is wrong (#552): an
// explicit null, a non-object, an include that is not an array of objects of string arrays, an
// exclude that is not an object of string arrays, or any other key (a misspelled exclude); and,
// with targeting set, an employerExclusions that is not an array of strings (or holds a null).
// PreflightCreate decodes the config best-effort, and encoding/json skips a wrong-typed field (an
// "exclude": [] decodes to nil), so without this a malformed exclude would pass the synchronous
// check and fail the job later. Anything it cannot attribute to targeting is left to the ordinary
// decode.
func checkTargetingShape(config json.RawMessage) error {
	var envelope map[string]json.RawMessage
	if json.Unmarshal(config, &envelope) != nil {
		return nil
	}
	var platformCfg map[string]json.RawMessage
	if json.Unmarshal(envelope["linkedInConfig"], &platformCfg) != nil {
		return nil
	}
	hasTargeting := false
	for k, raw := range platformCfg {
		if !strings.EqualFold(k, "targeting") {
			continue
		}
		hasTargeting = true
		var t linkedin.Targeting
		// Unknown keys are refused: a misspelled "exclude" would otherwise be dropped and the
		// campaign created without the caller's exclusions, a silently wider audience.
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if isJSONNull(raw) || dec.Decode(&t) != nil {
			return domain.WrapPreflightRefusal(fmt.Errorf("%w: linkedInConfig.targeting must be an object {\"include\": [{<facet>: [urn, ...]}], \"exclude\": {<facet>: [urn, ...]}}", domain.ErrCreateConfigInvalid))
		}
	}
	// With targeting set, employerExclusions is merged into exclude.employers and checked by
	// ValidateTargeting, so its JSON type is promised as a synchronous 400 too: a number entry
	// or a string would otherwise decode to blanks or nil and pass.
	if hasTargeting {
		for k, raw := range platformCfg {
			if !strings.EqualFold(k, "employerExclusions") || isJSONNull(raw) {
				continue
			}
			// Element by element: a []string decode turns a null element into "" without an
			// error, and validFacets would then drop it as blank.
			var list []json.RawMessage
			bad := json.Unmarshal(raw, &list) != nil
			for _, el := range list {
				var str string
				if bad || isJSONNull(el) || json.Unmarshal(el, &str) != nil {
					bad = true
					break
				}
			}
			if bad {
				return domain.WrapPreflightRefusal(fmt.Errorf("%w: linkedInConfig.employerExclusions must be an array of employer URN strings", domain.ErrCreateConfigInvalid))
			}
		}
	}
	return nil
}

// linkedinTargeting checks linkedInConfig.targeting before any job or request: refused while
// the deployment gate is off, and refused when linkedin.ValidateTargeting refuses it. Both are
// ErrCreateConfigInvalid pre-flight refusals, so PreflightCreate answers them with a synchronous
// 400 and Dispatch fails the job with the same sentence. Returns the normalised copy.
func linkedinTargeting(cfg linkedinConfig) (*linkedin.Targeting, error) {
	if cfg.Targeting == nil {
		return nil, nil
	}
	if !linkedinTargetingEnabled() {
		return nil, domain.WrapPreflightRefusal(fmt.Errorf("%w: linkedInConfig.targeting is disabled on this deployment (%s is not \"true\"); omit it, or ask an operator to set %s to \"true\"",
			domain.ErrCreateConfigInvalid, constants.EnvLinkedInAdsTargetingEnabled, constants.EnvLinkedInAdsTargetingEnabled))
	}
	// The create-only facets (#975) have their own gate, checked before the value rules.
	if err := linkedinExtraTargetingFacetsGate(cfg.Targeting); err != nil {
		return nil, err
	}
	// So do the search-based facets (#1015) and the list-based ones (#1047).
	if err := linkedinSearchTargetingFacetsGate(cfg.Targeting); err != nil {
		return nil, err
	}
	if err := linkedinListTargetingFacetsGate(cfg.Targeting); err != nil {
		return nil, err
	}
	// cfg.EmployerExclusions is exactly the runtime EmployerExclusions Dispatch hands the client
	// (no deployment default is added), so this checks the same merged list CreateCampaign does.
	t, err := linkedin.ValidateCreateTargeting(cfg.Targeting, cfg.EmployerExclusions, linkedinExtraTargetingFacetsEnabled(), linkedinSearchTargetingFacetsEnabled(), linkedinListTargetingFacetsEnabled())
	if err != nil {
		return nil, domain.WrapPreflightRefusal(fmt.Errorf("%w: linkedInConfig.targeting: %w", domain.ErrCreateConfigInvalid, err))
	}
	return t, nil
}

// linkedinCallToActionEnabled reports whether this deployment opted in to
// linkedInConfig.variants[].callToAction (#588). Read per call so it flips without a rebuild. Off by
// default: no call to action on an article dark post has been sent to a live LinkedIn account, and
// a refused one fails the dark post after the campaign group and campaign exist.
func linkedinCallToActionEnabled() bool {
	return os.Getenv(constants.EnvLinkedInAdsCallToActionEnabled) == "true"
}

// variantStringFields are the optional per-variant strings checkVariantsShape type-checks.
// videoAssetId (#586) is one too: a wrong-typed one would decode to "" in the best-effort
// pre-flight decode, skip the video gate and its 400, and fail the job in Dispatch's strict decode.
// thumbnailAssetId (#1044) and captionsAssetId (#1068) likewise.
var variantStringFields = []string{"name", "callToAction", "description", "videoAssetId", "thumbnailAssetId", "captionsAssetId"}

// checkVariantsShape refuses a linkedInConfig.variants entry whose name, callToAction or description
// (#588, #589) is not a JSON string, explicit null included. encoding/json skips a wrong-typed field
// in the best-effort pre-flight decode (a "callToAction": 1 decodes to ""), so without this a caller's
// value would be silently dropped: the creative named by default, or created with no button. A
// variants value that is not an array of objects is left to the ordinary decode.
func checkVariantsShape(config json.RawMessage) error {
	var envelope map[string]json.RawMessage
	if json.Unmarshal(config, &envelope) != nil {
		return nil
	}
	var platformCfg map[string]json.RawMessage
	if json.Unmarshal(envelope["linkedInConfig"], &platformCfg) != nil {
		return nil
	}
	for k, raw := range platformCfg {
		if !strings.EqualFold(k, "variants") {
			continue
		}
		var variants []map[string]json.RawMessage
		if json.Unmarshal(raw, &variants) != nil {
			return nil
		}
		for i, v := range variants {
			for vk, vraw := range v {
				for _, field := range variantStringFields {
					var str string
					if strings.EqualFold(vk, field) && (isJSONNull(vraw) || json.Unmarshal(vraw, &str) != nil) {
						return domain.WrapPreflightRefusal(fmt.Errorf("%w: linkedInConfig.variants[%d].%s must be a string; omit it for none", domain.ErrCreateConfigInvalid, i, field))
					}
				}
			}
		}
	}
	return nil
}

// linkedinVariants checks the optional per-variant callToAction and name (#588, #589) before any job
// or request: a callToAction is refused while the deployment gate is off, and both are refused when
// linkedin.ValidateVariantFields refuses them (an unknown label, two variants with one name). Both
// are ErrCreateConfigInvalid pre-flight refusals, so PreflightCreate answers them with a synchronous
// 400 and Dispatch fails the job with the same sentence. eventName is the brief's event name, or
// "" when it is not known; with one, a caller's name equal to another variant's
// "<event> | variant-N" default is refused too (linkedin.ValidateCreativeNames).
func linkedinVariants(cfg linkedinConfig, eventName string) error {
	for i, v := range cfg.Variants {
		if v.CallToAction != "" && !linkedinCallToActionEnabled() {
			return domain.WrapPreflightRefusal(fmt.Errorf("%w: linkedInConfig.variants[%d].callToAction is disabled on this deployment (%s is not \"true\"); omit it, or ask an operator to set %s to \"true\"",
				domain.ErrCreateConfigInvalid, i, constants.EnvLinkedInAdsCallToActionEnabled, constants.EnvLinkedInAdsCallToActionEnabled))
		}
	}
	if err := linkedin.ValidateVariantFields(cfg.Variants); err != nil {
		return domain.WrapPreflightRefusal(fmt.Errorf("%w: linkedInConfig.variants: %w", domain.ErrCreateConfigInvalid, err))
	}
	if err := linkedin.ValidateCreativeNames(eventName, cfg.Variants); err != nil {
		return domain.WrapPreflightRefusal(fmt.Errorf("%w: linkedInConfig.variants: %w", domain.ErrCreateConfigInvalid, err))
	}
	return nil
}

// linkedinPreflightEventName is the event name of the brief PreflightCreate runs for
// (model.CreatePreflightBrief), or "" when there is none or its fields do not decode, in which
// case the job decides.
func linkedinPreflightEventName(ctx context.Context) string {
	brief := model.CreatePreflightBrief(ctx)
	if brief == nil {
		return ""
	}
	bf, err := decodeBriefFields(brief)
	if err != nil {
		return ""
	}
	return bf.EventName
}

// checkObjectiveShape refuses a linkedInConfig.objective that is not a non-empty JSON string
// (#582), explicit null and "" included: the best-effort pre-flight decode skips a wrong-typed field, and a
// skipped objective would read as omitted and create a traffic campaign. The value itself is
// checked by linkedinObjective.
func checkObjectiveShape(config json.RawMessage) error {
	var envelope map[string]json.RawMessage
	if json.Unmarshal(config, &envelope) != nil {
		return nil
	}
	var platformCfg map[string]json.RawMessage
	if json.Unmarshal(envelope["linkedInConfig"], &platformCfg) != nil {
		return nil
	}
	for k, raw := range platformCfg {
		if !strings.EqualFold(k, "objective") {
			continue
		}
		var str string
		// An empty string decodes like an omitted field and is refused as null is.
		if isJSONNull(raw) || json.Unmarshal(raw, &str) != nil || str == "" {
			return domain.WrapPreflightRefusal(fmt.Errorf("%w: linkedInConfig.objective must be the string \"traffic\", \"conversions\", \"lead_generation\", \"engagement\", \"brand_awareness\" or \"video_views\"; omit it to let the bidding strategy decide", domain.ErrCreateConfigInvalid))
		}
	}
	return nil
}

// linkedinObjective resolves linkedInConfig.objective (#582) against the bidding plan and the
// validated conversions into the objectiveType the client creates ("" lets the strategy decide).
// Every refusal is an ErrCreateConfigInvalid pre-flight refusal: a synchronous 400 from
// PreflightCreate, and the same sentence failing the job from Dispatch.
//
//   - omitted: "" — automatic is WEBSITE_VISIT / MAX_CLICK, manual WEBSITE_CONVERSION / NONE.
//   - "engagement" (#836): ENGAGEMENT / MAX_CLICK ("Engagement clicks") for an image, video or
//     carousel create, automatic only; see linkedinEngagementObjective.
//   - "brand_awareness" (#983): BRAND_AWARENESS / MAX_REACH or MAX_IMPRESSION (awarenessGoal),
//     costType CPM, automatic only, behind LINKEDIN_ADS_BRAND_AWARENESS_ENABLED; see
//     linkedinBrandAwarenessObjective.
//   - "video_views" (#1000): VIDEO_VIEW / MAX_VIDEO_VIEW, costType CPV, for a video create,
//     automatic only, behind LINKEDIN_ADS_VIDEO_VIEWS_ENABLED; see linkedinVideoViewsObjective.
//   - "traffic": WEBSITE_VISIT. Automatic is MAX_CLICK. Manual (#675) is costType CPC,
//     optimizationTargetType NONE and unitCost = the bid — the manual CPC LinkedIn allows under
//     Website visits ("Ad Budget Type Allowable Combinations": row WEBSITE_VISIT allows NONE), and
//     the setup the bid lever re-bids (CampaignSettings.ManualCPC). Behind
//     LINKEDIN_ADS_TRAFFIC_MANUAL_BID_ENABLED: while it is off, traffic with manual is refused, as
//     before #675, rather than silently created as a conversions campaign.
//   - "conversions": WEBSITE_CONVERSION. Manual is the manual create unchanged. Automatic is
//     MAX_CONVERSION, LinkedIn's "Maximum delivery" for Website conversions, which LinkedIn will
//     not activate until a conversion is associated ("Create and Manage Campaigns",
//     li-lms-2026-02: "Campaigns optimizing for MAX_CONVERSION must have a conversion associated
//     with it to be activated"). DECISION (#582): it therefore REQUIRES linkedInConfig.conversions,
//     which this service associates right after the create. With none it is refused: a campaign
//     that can never be activated from this service is not created. It so inherits the
//     conversions gates — LINKEDIN_ADS_CONVERSIONS_ENABLED and global_marketing_ops — and an
//     association that fails after the create leaves the campaign PAUSED and created_degraded with
//     the step to associate it in Campaign Manager before activating (#552's degraded path).
func linkedinObjective(cfg linkedinConfig, plan bidPlan) (string, error) {
	// #674: a target cost is sent as unitCost beside MAX_CLICK or MAX_CONVERSION only. A lead gen
	// campaign (MAX_LEAD) or a document campaign (MAX_REACH by default) is another automated target
	// nobody has checked unitCost against, so it is refused rather than sent.
	// An engagement create (#836) is another: MAX_CLICK under ENGAGEMENT has not been checked with a
	// target either.
	// A brand awareness create (#983) bids MAX_REACH or MAX_IMPRESSION, and a video views create
	// (#1000) MAX_VIDEO_VIEW, automatic only.
	if plan.targetCost > 0 && (cfg.Objective == linkedinObjectiveLeadGeneration || cfg.Objective == linkedinObjectiveEngagement || cfg.Objective == linkedinObjectiveBrandAwareness || cfg.Objective == linkedinObjectiveVideoViews || cfg.Format == linkedin.FormatDocument) {
		return "", biddingInvalid(linkedinConfigKey, "targetAmount is accepted only for website visits (objective \"traffic\" or omitted) or website conversions (objective \"conversions\"), not for lead generation, engagement, brand awareness, video views or document ads; remove targetAmount")
	}
	switch cfg.Objective {
	case "":
		return "", nil
	case linkedinObjectiveTraffic:
		if plan.manual() && !linkedinTrafficManualBidEnabled() {
			return "", domain.WrapPreflightRefusal(fmt.Errorf("%w: linkedInConfig.objective \"traffic\" is offered with automatic bidding only; a manual bid is created under the website conversions objective, so choose objective \"conversions\" (or omit it) for manual bidding",
				domain.ErrCreateConfigInvalid))
		}
		return linkedin.ObjectiveWebsiteVisit, nil
	case linkedinObjectiveLeadGeneration:
		// #664: automatic bidding (MAX_LEAD) only. The deployment gate and the form are checked
		// by linkedinLeadGen, which both PreflightCreate and Dispatch run before any call.
		if plan.manual() {
			return "", domain.WrapPreflightRefusal(fmt.Errorf("%w: linkedInConfig.objective \"lead_generation\" is created with automatic bidding (optimising for leads, MAX_LEAD) only; omit the manual bid",
				domain.ErrCreateConfigInvalid))
		}
		return linkedin.ObjectiveLeadGeneration, nil
	case linkedinObjectiveEngagement:
		return linkedinEngagementObjective(cfg, plan)
	case linkedinObjectiveBrandAwareness:
		return linkedinBrandAwarenessObjective(cfg, plan)
	case linkedinObjectiveVideoViews:
		return linkedinVideoViewsObjective(cfg, plan)
	case linkedinObjectiveConversions:
		if !plan.manual() && len(cfg.Conversions) == 0 {
			gate := ""
			if !linkedinConversionsEnabled() {
				gate = fmt.Sprintf(" (linkedInConfig.conversions is disabled on this deployment until an operator sets %s to \"true\")", constants.EnvLinkedInAdsConversionsEnabled)
			}
			return "", domain.WrapPreflightRefusal(fmt.Errorf("%w: linkedInConfig.objective \"conversions\" with automatic bidding optimises for conversions (MAX_CONVERSION), which LinkedIn will not activate until a conversion is associated, so it requires linkedInConfig.conversions%s; name the conversion rule ids to associate, or choose manual bidding or objective \"traffic\"",
				domain.ErrCreateConfigInvalid, gate))
		}
		return linkedin.ObjectiveWebsiteConversion, nil
	}
	return "", domain.WrapPreflightRefusal(fmt.Errorf("%w: linkedInConfig.objective must be \"traffic\", \"conversions\", \"lead_generation\", \"engagement\", \"brand_awareness\" or \"video_views\"", domain.ErrCreateConfigInvalid))
}

// linkedinBidPlan resolves linkedInConfig's bidding choice. Unless linkedInConfig.objective names
// one (#582, linkedinObjective; "traffic" with manual is WEBSITE_VISIT / CPC / NONE behind its flag,
// #675), the OBJECTIVE follows it (decision 2026-10-13, Misha): automatic —
// the default — creates a WEBSITE_VISIT campaign optimising for clicks (MAX_CLICK), because
// MAX_CONVERSION, the only automated target WEBSITE_CONVERSION allows, needs a conversion
// association; manual creates the WEBSITE_CONVERSION
// campaign with costType CPC, optimizationTargetType NONE and unitCost = the bid — the setup the bid
// lever reads as a manual max CPC. See linkedin.campaignBidding for the citations.
//
// The create path writes LinkedIn amounts in USD at whole cents (the bid lever writes in the
// campaign's own currency since #821), so a manual amount must be a whole number of
// cents (linkedin.ValidateBidAmount, refused rather than rounded). LinkedIn's bid floor depends on
// the audience and is not a fixed figure this service can check ahead of it; its refusal fails the
// job.
//
// bidding.targetAmount (#674) is automatic bidding's optional target, sent as the campaign's
// unitCost beside MAX_CLICK or MAX_CONVERSION (linkedin.withTargetCost). Refused while
// LINKEDIN_ADS_TARGET_COST_ENABLED is off, when null, with a manual bid, and unless
// linkedin.ValidateTargetCost accepts it (whole cents, above zero, at most the contract ceiling).
func linkedinBidPlan(cfg linkedinConfig) (bidPlan, error) {
	const key = linkedinConfigKey
	bidding, target, err := linkedinTargetAmount(cfg.Bidding)
	if err != nil {
		return bidPlan{}, err
	}
	plan, err := resolveBidding(key, bidding)
	if err != nil {
		return plan, err
	}
	if target != nil {
		if plan.manual() {
			return bidPlan{}, biddingInvalid(key, "targetAmount is only accepted with automatic bidding; a manual campaign's bid is bidAmount, so remove targetAmount or choose strategy \"automatic\"")
		}
		if _, verr := linkedin.ValidateTargetCost(*target); verr != nil {
			reason, ok := linkedin.BidAmountReason(verr)
			if !ok {
				reason = "the target cost is not accepted by LinkedIn"
			}
			return bidPlan{}, biddingInvalid(key, "targetAmount: %s", reason)
		}
		plan.targetCost = *target
		return plan, nil
	}
	if !plan.manual() {
		return plan, nil
	}
	if _, verr := linkedin.ValidateBidAmount(plan.amount); verr != nil {
		reason, ok := linkedin.BidAmountReason(verr)
		if !ok {
			reason = "the bid is not accepted by LinkedIn"
		}
		return bidPlan{}, biddingInvalid(key, "bidAmount: %s", reason)
	}
	return plan, nil
}

// linkedinTargetCostEnabled reports whether this deployment opted in to
// linkedInConfig.bidding.targetAmount (#674). Read per call so it flips without a rebuild. Off by
// default: no automatic campaign with a unitCost target has been created by this service on a live
// account yet, and LinkedIn's documentation does not describe that pairing (linkedin.withTargetCost).
func linkedinTargetCostEnabled() bool {
	return os.Getenv(constants.EnvLinkedInAdsTargetCostEnabled) == "true"
}

// linkedinTargetAmount takes bidding.targetAmount (#674) off the bidding object before
// resolveBidding, which refuses it on every other platform, and returns the remaining object and
// the amount (nil when the key is absent). A present key is refused while
// LINKEDIN_ADS_TARGET_COST_ENABLED is off, and an explicit null always: only an absent target means
// "no target". The amount itself is checked by linkedinBidPlan against the resolved strategy.
func linkedinTargetAmount(b *biddingConfig) (*biddingConfig, *float64, error) {
	if b == nil || !b.targetAmountPresent {
		return b, nil, nil
	}
	if !linkedinTargetCostEnabled() {
		return nil, nil, biddingInvalid(linkedinConfigKey, "targetAmount is disabled on this deployment until an operator sets %s to \"true\"; remove targetAmount to create the campaign with automatic bidding and no target", constants.EnvLinkedInAdsTargetCostEnabled)
	}
	if b.TargetAmount == nil {
		return nil, nil, biddingInvalid(linkedinConfigKey, "targetAmount must be a number; null is refused — omit targetAmount for automatic bidding with no target")
	}
	target := *b.TargetAmount
	rest := *b
	rest.TargetAmount, rest.targetAmountPresent = nil, false
	return &rest, &target, nil
}

// checkDailyCapShape refuses a linkedInConfig.dailyCapUsd that is not a JSON number (#584),
// explicit null included: encoding/json would leave a string or null as "no cap", and a caller
// who asked for a cap must not get an uncapped campaign instead.
func checkDailyCapShape(config json.RawMessage) error {
	var envelope map[string]json.RawMessage
	if json.Unmarshal(config, &envelope) != nil {
		return nil
	}
	var platformCfg map[string]json.RawMessage
	if json.Unmarshal(envelope["linkedInConfig"], &platformCfg) != nil {
		return nil
	}
	for k, raw := range platformCfg {
		if !strings.EqualFold(k, "dailyCapUsd") {
			continue
		}
		var v float64
		if isJSONNull(raw) || json.Unmarshal(raw, &v) != nil {
			return domain.WrapPreflightRefusal(fmt.Errorf("%w: linkedInConfig.dailyCapUsd must be a number of US dollars, e.g. 20", domain.ErrCreateConfigInvalid))
		}
	}
	return nil
}

// linkedinDailyCap checks linkedInConfig.dailyCapUsd before any job or request (#584): it exists
// only beside lifetimeBudget, obeys LinkedIn's daily rules, and may not exceed the lifetime
// total. linkedin.ValidateDailyCap owns the rules; this maps its sentence to a 400.
func linkedinDailyCap(cfg linkedinConfig) error {
	if cfg.DailyCapUSD == nil {
		return nil
	}
	if _, err := linkedin.ValidateDailyCap(*cfg.DailyCapUSD, cfg.BudgetUSD, cfg.LifetimeBudget); err != nil {
		reason, ok := linkedin.BudgetAmountReason(err)
		if !ok {
			reason = "the daily cap is not accepted by LinkedIn"
		}
		return domain.WrapPreflightRefusal(fmt.Errorf("%w: linkedInConfig.dailyCapUsd: %s", domain.ErrCreateConfigInvalid, reason))
	}
	return nil
}

// linkedinLifetimeFloor refuses, before any job or request, a lifetime budget on a fixed
// schedule whose total is under LinkedIn's minimum for the flight, max($100, $10 × days) (#633):
// LinkedIn creates such a campaign but will not activate it. Days are the UTC start-through-end
// count linkedin.ValidateFixedScheduleLifetimeDates documents. A capped lifetime budget (#584)
// runs on a continuous schedule with its own dailyBudget, so linkedinDailyCap covers it instead.
// Malformed amounts and dates are left to the client's own refusals.
func linkedinLifetimeFloor(cfg linkedinConfig, now time.Time) error {
	if !cfg.LifetimeBudget || cfg.DailyCapUSD != nil {
		return nil
	}
	if err := linkedin.ValidateFixedScheduleLifetimeDates(cfg.BudgetUSD, cfg.StartDate, cfg.EndDate, now); err != nil {
		reason, ok := linkedin.BudgetAmountReason(err)
		if !ok {
			reason = "the lifetime budget is below LinkedIn's minimum for these dates"
		}
		return domain.WrapPreflightRefusal(fmt.Errorf("%w: linkedInConfig.budgetUsd: %s", domain.ErrCreateConfigInvalid, reason))
	}
	return nil
}

// derefFloat returns *p, or 0 for nil.
func derefFloat(p *float64) float64 {
	if p == nil {
		return 0
	}
	return *p
}

// PreflightCreate refuses, before the create job exists, a linkedInConfig that cannot be created as
// asked, as a synchronous 400:
//   - bidding: a wrong-typed `bidding` (checkBiddingShape) or a bid plan linkedinBidPlan refuses
//     (a targetAmount included, #674);
//   - conversions: a `conversions` that is not an array of strings (checkConversionsShape), or one
//     linkedinConversions refuses (the deployment gate off, or linkedin.ValidateConversions);
//   - targeting: a `targeting` whose JSON shape is wrong and, with targeting set, an
//     `employerExclusions` that is not an array of strings (checkTargetingShape); or a targeting
//     linkedinTargeting refuses (the deployment gate off, or linkedin.ValidateTargeting, which also
//     holds employerExclusions to the employers rule and checks the merged employer cap);
//   - adAccountId (#581): an `adAccountId` that is not a JSON string (checkAdAccountIDShape; null
//     reads as omitted), or an account selectLinkedInAccount refuses for the resolved connection;
//   - daily cap: a `dailyCapUsd` that is not a JSON number (checkDailyCapShape), or one
//     linkedinDailyCap refuses (linkedin.ValidateDailyCap) (#584);
//   - lifetime floor: an uncapped lifetime budget under max($100, $10 × flight days)
//     (linkedinLifetimeFloor, #633);
//   - delivery options (#667): an `audienceExpansionEnabled` or `offsiteDeliveryEnabled` that is
//     not a JSON boolean (checkDeliveryOptionsShape; null reads as omitted), or one
//     linkedinDeliveryOptions refuses (the deployment gate off, or the Audience Network on a text
//     create);
//   - creative rotation (#963): a `creativeSelection` that is not a JSON string
//     (checkCreativeSelectionShape; null reads as omitted), or one linkedinCreativeSelection
//     refuses (the deployment gate off, or a value other than OPTIMIZED or ROUND_ROBIN);
//   - a chosen campaign group (#1066): a `campaignGroupId` that is not a JSON string, or one
//     linkedinCampaignGroupID refuses (the deployment gate off, or not an id or group URN). The
//     group itself is read only in Dispatch.
//
// It never calls LinkedIn (adAccountId needs only the database read a create's resolution makes),
// so every other outcome is ErrPreflightNotApplicable; a config that does not decode is otherwise
// left to Dispatch.
func (d *LinkedInDispatcher) PreflightCreate(ctx context.Context, projectID string, platform model.Provider, config json.RawMessage) error {
	// A wrong-typed `bidding` is a synchronous 400 even though most type errors are not (the
	// conversions, targeting and adAccountId shape checks below are the other exceptions).
	if err := checkBiddingShape(config, "linkedInConfig"); err != nil {
		return err
	}
	// BEST-EFFORT decode (PR #332 review): encoding/json fills every field it can and skips a
	// field with the wrong type, so an unrelated broken field (a string budget) must not let an
	// invalid bidding fail open into a 202. The bid plan runs on what decoded; a field that did
	// not decode is its zero value, which no plan rule reads as a refusal. The decode error itself
	// stays "not applicable" — only bidding, conversions, targeting (with employerExclusions
	// when targeting is set) and adAccountId are promised as a synchronous 400.
	var cfg linkedinConfig
	_ = unmarshalPlatformConfig(config, "linkedInConfig", &cfg)
	plan, err := linkedinBidPlan(cfg)
	if err != nil {
		return err
	}
	// linkedInConfig.conversions (#552) is promised as a synchronous 400 too, a wrong JSON type
	// included.
	if err := checkConversionsShape(config); err != nil {
		return err
	}
	conversions, err := linkedinConversions(cfg)
	if err != nil {
		return err
	}
	// linkedInConfig.objective (#582), after conversions so a disabled conversions list is named
	// first; MAX_CONVERSION's conversion requirement is checked against the validated list.
	if err := checkObjectiveShape(config); err != nil {
		return err
	}
	cfg.Conversions = conversions
	// The Brand awareness goal's JSON type (#983) before the objective reads it: a wrong type
	// decodes as omitted and would be refused as missing.
	if err := checkAwarenessGoalShape(config); err != nil {
		return err
	}
	if _, err := linkedinObjective(cfg, plan); err != nil {
		return err
	}
	// The Brand awareness goal likewise: a goal with another objective, or while the gate is off, is
	// refused rather than dropped.
	if _, err := linkedinAwarenessGoal(cfg); err != nil {
		return err
	}
	// The bidding options (#1014): their JSON types, then the gate and the rules.
	if err := checkBidOptionsShape(config); err != nil {
		return err
	}
	if _, err := linkedinBidOptions(cfg, plan); err != nil {
		return err
	}
	// linkedInConfig.targeting (#552) is promised as a synchronous 400 too. checkTargetingShape
	// refuses a targeting whose JSON shape is wrong; the best-effort decode above would otherwise
	// leave it nil or partial.
	if err := checkTargetingShape(config); err != nil {
		return err
	}
	if _, err := linkedinTargeting(cfg); err != nil {
		return err
	}
	// linkedInConfig.locationFacet (#837) likewise, a wrong JSON type included.
	if err := checkLocationFacetShape(config); err != nil {
		return err
	}
	if _, err := linkedinLocationFacet(cfg); err != nil {
		return err
	}
	// linkedInConfig.adAccountId (#581) is a synchronous 400 when it is not a JSON string (the
	// best-effort decode above would leave it "" and skip the account check), and when it names an
	// account a create would refuse. The account check needs the resolution a create uses (a
	// database read, no LinkedIn call); a resolution that fails is left to Dispatch, which reports
	// the connection fault itself.
	if err := checkAdAccountIDShape(config); err != nil {
		return err
	}
	if strings.TrimSpace(cfg.AdAccountID) != "" {
		if res, rerr := d.creds.resolve(ctx, projectID, platform); rerr == nil && res != nil {
			if _, serr := selectLinkedInAccount(res, cfg.AdAccountID); serr != nil {
				return serr
			}
		}
	}
	// linkedInConfig.variants[].name, callToAction and description (#588, #589) are promised as a
	// synchronous 400 too, a wrong JSON type included.
	if err := checkVariantsShape(config); err != nil {
		return err
	}
	if err := linkedinVariants(cfg, linkedinPreflightEventName(ctx)); err != nil {
		return err
	}
	// linkedInConfig.dailyCapUsd (#584) is a synchronous 400 too, a wrong JSON type included.
	if err := checkDailyCapShape(config); err != nil {
		return err
	}
	if err := linkedinDailyCap(cfg); err != nil {
		return err
	}
	// linkedInConfig.format and textAds (#586) are promised as a synchronous 400 too, a wrong
	// JSON type included. The bid plan resolved above is reused: a text create needs a manual one.
	if err := checkFormatShape(config); err != nil {
		return err
	}
	format, err := linkedinFormat(cfg, plan)
	if err != nil {
		return err
	}
	// A carousel card image whose recorded shape is not square (#665) is a synchronous 400 too.
	if format == linkedin.FormatCarousel {
		if err := d.checkCarouselCardShapes(ctx, cfg); err != nil {
			return err
		}
	}
	// Video variants (#586): the feature gate and the request shape are a synchronous 400 too.
	if err := checkLinkedInVideoVariants(cfg); err != nil {
		return err
	}
	// The fixed-schedule lifetime floor (#633), so the caller gets the 400 before a job exists.
	if err := linkedinLifetimeFloor(cfg, time.Now()); err != nil {
		return err
	}
	// linkedInConfig.jobFunctions (#585) likewise, a wrong JSON type included.
	if err := checkJobFunctionsShape(config); err != nil {
		return err
	}
	if _, err := linkedinJobFunctions(cfg); err != nil {
		return err
	}
	// Audience Expansion and the Audience Network (#667) likewise, a wrong JSON type included.
	if err := checkDeliveryOptionsShape(config); err != nil {
		return err
	}
	delivery, err := linkedinDeliveryOptions(cfg)
	if err != nil {
		return err
	}
	// Creative rotation (#963) likewise, a wrong JSON type included.
	if err := checkCreativeSelectionShape(config); err != nil {
		return err
	}
	if _, err := linkedinCreativeSelection(cfg); err != nil {
		return err
	}
	// Lead Gen Form campaigns (#664) likewise, a wrong JSON type included, after the delivery
	// options so the Audience Network rule sees the validated choice.
	if err := checkLeadGenShape(config); err != nil {
		return err
	}
	if _, err := linkedinLeadGen(cfg, delivery); err != nil {
		return err
	}
	// A chosen campaign group (#1066) likewise, a wrong JSON type included. The group itself is read
	// in Dispatch, before anything is created.
	if err := checkCampaignGroupIDShape(config); err != nil {
		return err
	}
	if _, err := linkedinCampaignGroupID(cfg); err != nil {
		return err
	}
	return domain.ErrPreflightNotApplicable
}

// LinkedInDispatcher creates LinkedIn campaigns for the orchestrator.
type LinkedInDispatcher struct {
	creds *credsSource
	// clients caches the built *linkedin.Client per connection, exactly as RedditDispatcher and
	// MicrosoftDispatcher do. Wired by LFXV2-3033.
	//
	// The benefit depends on the CREDENTIAL SHAPE, and for the shape real connections use it is
	// a saved token round-trip, not merely allocation:
	//
	//   - A REFRESH-CAPABLE connection (one storing a refresh token, which linkedinCredentials
	//     passes through) performs an OAuth exchange on the FIRST request of every new client.
	//     No access-token expiry is persisted, so the injected-token branch in token.go is dead
	//     and cannot short-circuit it — see the "EVERY refresh-capable client performs a token
	//     exchange on its first request" note there. A client rebuilt per resolve therefore
	//     re-mints per resolve, exactly as Google Ads and Reddit do, and caching removes that.
	//   - A BEARER-ONLY connection performs no exchange at construction or after, so for that
	//     shape the win really is allocation only.
	//
	// The wiring test asserts client IDENTITY rather than a token hit count because identity
	// holds for BOTH shapes; a count would pin only whichever fixture the test happens to use
	// (the bearer-only one counts zero either way, and would prove nothing).
	//
	// Sharing one instance across concurrent callers is safe for this client specifically: every
	// field written after construction — the cached access token and its expiry, the adopted
	// rotated refresh token and its expiry, and the in-flight single-flight handle — is written
	// exclusively under c.tokenMu, which is never held across the network call, and no method
	// stores per-call state on the receiver. c.creds and c.cfg are written once at construction
	// and read-only thereafter. That is the same mutex-guarded property Reddit and Microsoft
	// rely on, verified against this client rather than inherited from them.
	clients *clientCache
	opts    []linkedin.Option
	// creatives and assets resolve variants[].imageAssetId and videoAssetId (linkedin_creative.go). Bound by
	// registerDispatchers; nil in direct-construction tests, where an asset-backed variant
	// fails pre-create and the reserver reserves nothing.
	creatives creativeAssetReader
	assets    *AssetReserver
	// entities caches targeting typeahead answers (#585, linkedin_lookups.go).
	entities *targetingEntityCache
	// entityNames caches industry and geo names for the audience read (#887,
	// linkedin_audience_names.go).
	entityNames *targetingNameCache
	// nameLookups shares one in-flight name lookup among concurrent audience reads (#887).
	nameLookups singleflight.Group
	// listLookups shares one in-flight list-facet read among concurrent cold reads (#1047,
	// linkedin_lookups.go).
	listLookups singleflight.Group
}

// NewLinkedInDispatcher builds the adapter from the connection repo + encryptor.
func NewLinkedInDispatcher(repo connReader, enc domain.Encryptor, opts ...linkedin.Option) *LinkedInDispatcher {
	return &LinkedInDispatcher{creds: newCredsSource(repo, enc), clients: newClientCache(), entities: newTargetingEntityCache(), entityNames: newTargetingNameCache(), opts: opts}
}

// Dispatch implements service.PlatformDispatcher for LinkedIn.
//
// RETRY CAVEAT: unlike the reddit/twitter clients, the LinkedIn client's CreateCampaign
// is NOT idempotent — dark posts and creatives have no name-based find-or-create lookup,
// so a blind re-dispatch after an ambiguous failure would DUPLICATE them. A non-nil
// partial result returned alongside an error therefore means "may exist — do NOT blindly
// retry"; the orchestrator RETAINS the claim on it, and safe re-dispatch depends on the
// planned per-(brief, platform) single-flight guard (LFXV2-2665). Callers must not treat
// a LinkedIn ambiguous error as freely retryable the way name-idempotent platforms are.
func (d *LinkedInDispatcher) Dispatch(ctx context.Context, brief *model.CampaignBrief, platform model.Provider, config json.RawMessage) (camp *model.Campaign, err error) {
	// The connection checks are resolveLinkedInCredentials, the helper ToggleStatus and
	// ReadMetrics share, so create and toggle accept EXACTLY the same connections and tag each
	// defect the same way — an empty account id included, which now names the missing choice
	// (ErrAccountNotSelected) instead of failing bare. Its errors are wrapped with notCreated
	// HERE: the claim-release contract is create-only, so the helper does not carry it.
	// d.creds.resolve, not an existingResolver: Dispatch CREATES, so it is governed by the
	// forced-system flag rather than by an account a campaign was previously created under.
	res, creds, err := d.resolveLinkedInCredentials(ctx, brief.ProjectID, platform, d.creds.resolve)
	if err != nil {
		return nil, notCreated(err)
	}
	// Record WHICH ACCOUNT served this campaign on every exit that returns a row —
	// including the UNCONFIRMED/degraded paths that return a campaign alongside an error.
	// See stampProvenance for why this is a defer on the named return, not a per-return call.
	defer func() { res.stampProvenance(camp) }()

	// A wrong-typed adAccountId fails with PreflightCreate's sentence, not the strict decode's.
	if err := checkAdAccountIDShape(config); err != nil {
		return nil, notCreated(err)
	}
	// So does a wrong-typed audienceExpansionEnabled or offsiteDeliveryEnabled (#667).
	if err := checkDeliveryOptionsShape(config); err != nil {
		return nil, notCreated(err)
	}
	// And a wrong-typed leadGenForm or leadGenCallToAction (#664).
	if err := checkLeadGenShape(config); err != nil {
		return nil, notCreated(err)
	}
	// And a wrong-typed creativeSelection (#963).
	if err := checkCreativeSelectionShape(config); err != nil {
		return nil, notCreated(err)
	}
	// And a wrong-typed campaignGroupId (#1066).
	if err := checkCampaignGroupIDShape(config); err != nil {
		return nil, notCreated(err)
	}
	// And a wrong-typed awarenessGoal (#983).
	if err := checkAwarenessGoalShape(config); err != nil {
		return nil, notCreated(err)
	}
	// And a wrong-typed manualCostType, costCapUsd or leadOptimization (#1014).
	if err := checkBidOptionsShape(config); err != nil {
		return nil, notCreated(err)
	}
	// And a wrong-typed documentAssetId, documentTitle or documentIntroText (#665).
	if err := checkDocumentShape(config); err != nil {
		return nil, notCreated(err)
	}
	// A wrong-typed bidding object fails with PreflightCreate's refusal, not the strict decode's
	// (PR #677 review): biddingConfig.UnmarshalJSON rejects a string or object targetAmount (or
	// bidAmount, or strategy) with a plain error that carries neither ErrCreateConfigInvalid nor
	// PreflightRefusal, so a job that skipped the pre-flight would fail as a generic creation
	// failure instead of the actionable 400 sentence. Pure, so it runs before the decode.
	if err := checkBiddingShape(config, "linkedInConfig"); err != nil {
		return nil, notCreated(err)
	}
	var cfg linkedinConfig
	if err := unmarshalPlatformConfig(config, "linkedInConfig", &cfg); err != nil {
		return nil, notCreated(err)
	}
	// linkedInConfig.adAccountId (#581): the resolved account, or — with account selection on —
	// one of the LF system row's grants, whose account AND org replace the row's below. Decided
	// before anything else reads the account or org, so the runtime allowlist, the org check and
	// the recorded provenance all describe the account the campaign is created in. res is
	// reassigned, so the deferred stampProvenance above records the selected resolution.
	selected, serr := selectLinkedInAccount(res, cfg.AdAccountID)
	if serr != nil {
		return nil, notCreated(serr)
	}
	res = selected

	// The org id is creation-only (the toggle and metrics paths never read it), so it is
	// checked here rather than in the shared helper. The helper has already refused an empty
	// account id.
	orgID := strings.TrimSpace(res.providerConfig["org_id"])
	accountID := strings.TrimSpace(res.accountID)
	if orgID == "" {
		return nil, notCreated(linkedInMissingOrgIDRefusal(res))
	}
	// The bidding choice, validated before any upstream call (its shape is checked above, before
	// the decode); recorded on every returned row.
	plan, err := linkedinBidPlan(cfg)
	if err != nil {
		return nil, notCreated(err)
	}
	// Conversion rule ids (#552), gated and validated before any upstream call; the
	// de-duplicated copy replaces the request's, for the client and the stored snapshot.
	if err := checkConversionsShape(config); err != nil {
		return nil, notCreated(err)
	}
	if cfg.Conversions, err = linkedinConversions(cfg); err != nil {
		return nil, notCreated(err)
	}
	// The objective (#582), against the plan and the validated conversions, before any call.
	if err := checkObjectiveShape(config); err != nil {
		return nil, notCreated(err)
	}
	objective, err := linkedinObjective(cfg, plan)
	if err != nil {
		return nil, notCreated(err)
	}
	// The Brand awareness goal (#983). Its JSON type is checked before the strict decode, above.
	awarenessGoal, err := linkedinAwarenessGoal(cfg)
	if err != nil {
		return nil, notCreated(err)
	}
	// The bidding options (#1014). Their JSON types are checked before the strict decode, above.
	bidOptions, err := linkedinBidOptions(cfg, plan)
	if err != nil {
		return nil, notCreated(err)
	}
	// A manual CPM bid is not a cost per click: the row records the strategy but no max_cpc_bid,
	// which the bid lever and the indexer read as CPC (as Reddit's CPM bid, #943).
	if bidOptions.manualCostType == linkedin.ManualCostTypeCPM {
		plan.nonCPC = true
	}
	// Caller targeting (#552), gated and validated before any upstream call. The normalised copy
	// replaces the request's, so the client and the stored snapshot both see it.
	if err := checkTargetingShape(config); err != nil {
		return nil, notCreated(err)
	}
	if cfg.Targeting, err = linkedinTargeting(cfg); err != nil {
		return nil, notCreated(err)
	}
	// The location facet (#837), validated before any upstream call. Omitted stays omitted, so a
	// create without it stores the snapshot it always did.
	if err := checkLocationFacetShape(config); err != nil {
		return nil, notCreated(err)
	}
	if cfg.LocationFacet, err = linkedinLocationFacet(cfg); err != nil {
		return nil, notCreated(err)
	}
	// Per-variant name, call to action and description (#588, #589), gated and validated before
	// any upstream call.
	if err := checkVariantsShape(config); err != nil {
		return nil, notCreated(err)
	}
	if err := linkedinVariants(cfg, ""); err != nil {
		return nil, notCreated(err)
	}
	// The daily cap beside a lifetime budget (#584), checked again here: PreflightCreate refuses
	// it synchronously, but a job reaching Dispatch some other way must not turn a null or
	// mistyped cap into an uncapped campaign.
	if err := checkDailyCapShape(config); err != nil {
		return nil, notCreated(err)
	}
	if err := linkedinDailyCap(cfg); err != nil {
		return nil, notCreated(err)
	}
	// The campaign format (#586), gated and validated before any upstream call. The stored
	// value ("text", or "" for the default) replaces the request's, for the client and the
	// snapshot.
	if err := checkFormatShape(config); err != nil {
		return nil, notCreated(err)
	}
	if cfg.Format, err = linkedinFormat(cfg, plan); err != nil {
		return nil, notCreated(err)
	}
	if err := linkedinLifetimeFloor(cfg, time.Now()); err != nil {
		return nil, notCreated(err)
	}
	// Job functions (#585), validated before any upstream call; the de-duplicated copy replaces
	// the request's, for the client and the stored snapshot.
	if err := checkJobFunctionsShape(config); err != nil {
		return nil, notCreated(err)
	}
	if cfg.JobFunctions, err = linkedinJobFunctions(cfg); err != nil {
		return nil, notCreated(err)
	}
	// Audience Expansion and the Audience Network (#667), gated and validated before any upstream
	// call, after the format so a text create's Audience Network is refused. Their JSON type is
	// checked before the strict decode, above.
	delivery, err := linkedinDeliveryOptions(cfg)
	if err != nil {
		return nil, notCreated(err)
	}
	// Creative rotation (#963), gated and validated before any upstream call. Its JSON type is
	// checked before the strict decode, above.
	creativeSelection, err := linkedinCreativeSelection(cfg)
	if err != nil {
		return nil, notCreated(err)
	}
	// A chosen campaign group (#1066), gated and validated before any upstream call; the bare id
	// replaces the request's, for the client and the stored snapshot. Its JSON type is checked
	// before the strict decode, above.
	if cfg.CampaignGroupID, err = linkedinCampaignGroupID(cfg); err != nil {
		return nil, notCreated(err)
	}
	// Lead Gen Form campaigns (#664), gated and validated before any upstream call. Their JSON
	// type is checked before the strict decode, above.
	leadGen, err := linkedinLeadGen(cfg, delivery)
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
	// Reject an empty variant set BEFORE any upstream create. The client also refuses
	// it (nil, err) after its own validation, but checking up front avoids the wasted
	// input build + upstream round-trip and keeps the claim-release semantics obvious
	// (a pre-create failure releases the claim). Credential/connection resolution has
	// already happened above; this only short-circuits the create itself.
	if cfg.Format == "" && len(cfg.Variants) == 0 {
		return nil, notCreated(domain.PreflightRefusalf("linkedin campaign creation requires at least one creative variant"))
	}
	if err := checkLinkedInVideoVariants(cfg); err != nil {
		return nil, notCreated(err)
	}
	bf, err := decodeBriefFields(brief)
	if err != nil {
		return nil, notCreated(err)
	}
	// Stored variant images are resolved and validated BEFORE anything is created; the
	// reservation is held until the upload inside CreateCampaign is done.
	media, releaseImages, err := d.resolveLinkedInImages(ctx, brief, &cfg)
	if err != nil {
		return nil, notCreated(err)
	}
	defer releaseImages()
	// A document create's PDF (#665), resolved and validated the same way before anything is
	// created; a document create names no image, so its reservation is the only one held.
	document, releaseDocument, err := d.resolveLinkedInDocument(ctx, brief, &cfg)
	if err != nil {
		return nil, notCreated(err)
	}
	defer releaseDocument()

	// Build the runtime config from the connection (account/org) plus any richer
	// bits the caller supplied in config (targeting profiles / exclusions the
	// connection doesn't persist). The single account is always present so
	// AdAccountID defaults resolve.
	// The runtime allowlist is sourced ONLY from the resolved account: the connection's own, or
	// the one grant selectLinkedInAccount scoped res to (#581), with that grant's org. Do NOT
	// append a caller-supplied adAccountId — that would defeat the client's cross-tenant
	// fail-closed check (targeting.go), letting any account reachable by the bearer token be
	// treated as authorized and paired with this connection's org. selectLinkedInAccount has
	// already refused every other value before an upstream call.
	runtime := linkedin.RuntimeConfig{
		DefaultAccountID:   accountID,
		DefaultOrgID:       orgID,
		Accounts:           []linkedin.Account{{AccountID: accountID, OrgID: orgID, Label: res.label}},
		TargetingProfiles:  cfg.TargetingProfiles,
		EmployerExclusions: cfg.EmployerExclusions,
	}
	// Trimmed once, and the TRIMMED value reaches the client — otherwise a whitespace-padded
	// value that matches the account would reach the client as a different (padded) one.
	// selectLinkedInAccount has made accountID equal to it whenever it is non-empty.
	adAccountID := strings.TrimSpace(cfg.AdAccountID)

	// hsToken is a documented TOP-LEVEL config envelope field (docs/api-catalog.md);
	// a request-supplied token takes precedence over the brief blobs, so a config
	// hsToken drives the dark-post utm_campaign instead of being silently ignored.
	hsToken, err := envelopeHSToken(config)
	if err != nil {
		return nil, notCreated(err) // a wrong-typed hsToken is a caller error (pre-create)
	}
	if hsToken == "" {
		hsToken = bf.HSToken
	}

	stageToken, tacticToken := model.DispatchLabels(ctx).NameTokens()
	in := linkedin.CampaignInput{
		EventName:       bf.EventName,
		RegistrationURL: bf.RegistrationURL,
		HSToken:         hsToken,
		// Project stamped from the authenticated scope, not caller JSON (api-catalog).
		Project:          brief.ProjectID,
		BudgetUSD:        cfg.BudgetUSD,
		LifetimeBudget:   cfg.LifetimeBudget,
		DailyCapUSD:      derefFloat(cfg.DailyCapUSD),
		StartDate:        cfg.StartDate,
		EndDate:          cfg.EndDate,
		GeoTargets:       cfg.GeoTargets,
		TargetingProfile: cfg.TargetingProfile,
		Variants:         cfg.Variants,
		AdAccountID:      adAccountID,
		Images:           media.images,
		Videos:           media.videos,
		VideoThumbnails:  media.thumbnails,
		VideoCaptions:    media.captions,
		ManualCPCBid:     plan.amount,
		TargetCost:       plan.targetCost,
		Objective:        objective,
		AwarenessGoal:    awarenessGoal,
		ManualCostType:   bidOptions.manualCostType,
		CostCap:          bidOptions.costCap,
		Conversions:      cfg.Conversions,
		Targeting:        cfg.Targeting,
		LocationFacet:    cfg.LocationFacet,
		Format:           cfg.Format,
		TextAds:          cfg.TextAds,
		// A carousel create's cards (#665), their asset ids canonicalised by resolveLinkedInImages.
		CarouselCards:     cfg.CarouselCards,
		CarouselIntroText: cfg.CarouselIntroText,
		// A document create's PDF and text (#665), the asset id canonicalised by
		// resolveLinkedInDocument.
		Document:          document,
		DocumentAssetID:   cfg.DocumentAssetID,
		DocumentTitle:     cfg.DocumentTitle,
		DocumentIntroText: cfg.DocumentIntroText,
		BoostPost:         cfg.BoostPost,
		JobFunctions:      cfg.JobFunctions,
		DeliveryOptions:   delivery,
		CreativeSelection: creativeSelection,
		LeadGen:           leadGen,
		CampaignGroupID:   cfg.CampaignGroupID,

		// The name labels of the CLAIMED row (multi-campaign cs-4): its stored funnel stage and
		// tactic (model.DispatchLabels) and its slot version, never the request's. Slot 2 on gets
		// a "#<n>" token, so it never shares slot 1's name — and so the client's by-name reuse
		// lookup never binds it to slot 1's campaign. The name also carries the request's Region
		// (from geoTargets, #587) and Objective (from bidding), so a retry that changes either
		// composes a different name and is not reused by it; a retry spanning #587 itself still
		// finds a pre-#587 campaign through the client's legacy-name fallback.
		StageToken: stageToken,
		Tactic:     tacticToken,
		SlotToken:  model.SlotNameToken(model.DispatchSlotVersion(ctx)),
		// The edition the names are tied to (#721), from the STORED brief, never the request: its
		// id ends the campaign group name and its edition year joins a year-less event name, so
		// another edition's group and campaign are never reused, while a retry of this brief
		// composes the same names and finds its own.
		BriefID:     brief.ID,
		EditionYear: briefEditionYear(brief),
	}

	client := linkedin.NewClient(linkedinCredentials(creds, linkedinConnectionLabel(res), linkedinConnID(res)), runtime, d.opts...)

	// Release the claim ONLY when result==nil (definitely nothing created). Do NOT
	// gate on an empty CampaignID: LinkedIn returns a NON-NIL result even on a
	// DEFINITE campaign failure once the campaign GROUP was created (a permanent
	// resource carrying CampaignGroupID) — and on an ambiguous campaign create it
	// returns a non-nil name-only partial with an empty CampaignID. Both must RETAIN
	// the claim so a retry doesn't duplicate the group/campaign.
	result, cerr := client.CreateCampaign(ctx, in)
	if cerr != nil {
		// Name LinkedIn's reason for a definite refusal (#696): its error code only, an enum-shaped
		// token, never the message or body, which can echo request input. Before this, a 400 left
		// nothing in the logs but the status, and its cause had to be found by repeating the call
		// by hand.
		if code := linkedin.UpstreamErrorCode(cerr); code != "" {
			status, _ := domain.UpstreamStatus(cerr)
			// Dispatch runs from the orchestrator's root context, which carries no request
			// attributes, so the line names its project and brief itself.
			slog.WarnContext(ctx, "linkedin create request refused",
				"project_id", brief.ProjectID, "brief_id", brief.ID,
				"upstream_status", status, "linkedin_error_code", code)
		}
		if result == nil {
			if linkedinConnectionDefect(cerr) {
				// Nothing was created, which is what result==nil already established — either
				// the client failed closed BEFORE sending a request, or a non-mutating
				// (find-existing GET) request was answered 401, which POSTed nothing. An
				// expiry on a mutating request is outcome-AMBIGUOUS and returns a non-nil
				// partial, so it never reaches this arm; it takes the retain-the-claim branch
				// below like any other ambiguous create.
				return nil, notCreated(res.systemScoped(linkedinExpiry(cerr)))
			}
			return nil, notCreated(fmt.Errorf("linkedin campaign creation failed before any upstream create: %w", cerr))
		}
		// A non-nil result means a permanent resource exists (campaign group, and maybe
		// the campaign). This covers BOTH an ambiguous create AND a definite campaign
		// failure after a successful group create — either way the claim must be retained.
		return campaignFromLinkedIn(ctx, result, linkedinCreativeCount(cfg), cfg), fmt.Errorf("linkedin campaign creation incomplete (a campaign group and/or campaign may exist): %w", cerr)
	}
	bidApplied = result.BidApplied
	return campaignFromLinkedIn(ctx, result, linkedinCreativeCount(cfg), cfg), nil
}

// cachedLinkedInClient returns the client for this connection, building it only when there is no
// live entry for the row identity the credential just resolved from.
//
// Shared by the TOGGLE and METRICS paths, which build an IDENTICAL client: both scope their work
// to the connection's own account, so the RuntimeConfig reduces to that single account. It is
// built HERE rather than by each caller so the two cannot drift into different configs behind one
// cache key — a shared key with divergent construction is how a cache starts serving one path's
// client to another.
//
// Dispatch is deliberately NOT a caller. It builds a RuntimeConfig carrying DefaultOrgID and the
// per-request TargetingProfiles/EmployerExclusions from the campaign config, so its client VARIES
// per call under a cache key that does not; caching it here would let one campaign's targeting
// serve another's. That is the same reason Google Ads' create path stays uncached.
//
// Entry validation is the credential's own (row id + version), so a rotation invalidates the
// client in the same step that invalidates the credential; a stale client is a stale credential.
func (d *LinkedInDispatcher) cachedLinkedInClient(projectID string, platform model.Provider, res *resolved, creds linkedinCreds, accountID string) *linkedin.Client {
	key, connID, version := res.cacheIdentity(projectID, platform)
	if res.grantAccount != "" {
		// One system row now serves its default account and each granted one (#581), and the
		// client's RuntimeConfig names exactly one: without the account in the key, a pause on a
		// granted account would reuse the default account's client and address the wrong one.
		key.projectID += "\x00grant:" + res.grantAccount
	}
	build := func() *linkedin.Client {
		runtime := linkedin.RuntimeConfig{
			DefaultAccountID: accountID,
			Accounts:         []linkedin.Account{{AccountID: accountID, Label: res.label}},
		}
		return linkedin.NewClient(linkedinCredentials(creds, linkedinConnectionLabel(res), linkedinConnID(res)), runtime, d.opts...)
	}
	built, err := d.clients.buildOnce(key, connID, version, func() (any, error) {
		return build(), nil
	})
	if err != nil {
		// Unreachable: the closure above never returns an error. Build directly rather than
		// propagating, so this helper keeps its total signature.
		return build()
	}
	client, isClient := built.(*linkedin.Client)
	if !isClient {
		// Unreachable: this cache is written only by the closure above. Rebuild rather than
		// assert, so a future second writer cannot turn a type confusion into a panic.
		return build()
	}
	return client
}

// ToggleStatus pauses or resumes an existing LinkedIn campaign on the platform. It resolves
// the connection (active + access token; the toggle needs the account id but not the org id,
// which is creation-only), builds the client, and CASCADES via UpdateCampaignAndCreativesStatus:
// a RestLi PARTIAL_UPDATE of the campaign status, then discovery of the campaign's creatives
// (LinkedIn persists only a creative count, not ids) and a PARTIAL_UPDATE of each creative's
// intendedStatus — because creatives are created DRAFT, so activating only the campaign would
// not serve. campaign is the persisted row; only campaign.PlatformCampaignID (the numeric
// campaign id) is used. status is model.CampaignRunActive/Paused. An UNCONFIRMED outcome
// (including a partial cascade) is wrapped so the caller reports "verify before retry".
func (d *LinkedInDispatcher) ToggleStatus(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, status string) error {
	liStatus, err := linkedinRunStatus(status)
	if err != nil {
		return err
	}
	// An ADOPTED row is un-paused in Campaign Manager, as on every platform (linkedin_adopt.go).
	if liStatus == linkedin.StatusActive && linkedInAdopted(campaign) {
		return errLinkedInAdoptedActivate(campaign)
	}
	res, creds, err := d.resolveLinkedInCredentials(ctx, projectID, platform, d.creds.existingResolver(linkedInCreationAccountID(campaign)))
	if err != nil {
		return err
	}
	accountID := strings.TrimSpace(res.accountID)
	client := d.cachedLinkedInClient(projectID, platform, res, creds, accountID)
	// Provenance BEFORE the mutation, and before the creative-servability question the client
	// answers below. A campaign id is unique only within an ad account, so a connection
	// re-pointed since create would address an unrelated campaign — and this path CHANGES
	// delivery, so a collision pauses or activates something this project does not own.
	//
	// Ordering is load-bearing: UpdateCampaignAndCreativesStatus discovers the campaign's
	// creatives and refuses an activate with none servable (linkedin.IsNotServable →
	// ErrCampaignNotProvisioned). Run against a FOREIGN account that discovery describes a
	// DIFFERENT campaign, so answering "no servable creatives" there would explain the wrong
	// campaign — and it would have contacted LinkedIn to do it. The mismatch is the answer.
	if err := verifyLinkedInAccountMatch("toggle linkedin campaign status", campaign, accountID); err != nil {
		return err
	}

	// Cascade to the campaign's creatives too: CreateCampaign leaves them DRAFT, so
	// activating only the campaign would not serve (a DRAFT creative never serves, and the
	// creative's effective status is gated by the campaign). The client discovers the
	// creatives (LinkedIn persists only a count) and lifts each DRAFT→ACTIVE (or holds PAUSED).
	//
	// An ADOPTED row (only ever PAUSE here — ACTIVATE was refused above) addresses the campaign
	// ALONE, as the siblings do: its creatives are not this service's, and pausing them too would
	// leave each to be re-activated by hand when the campaign is un-paused in Campaign Manager.
	// A campaign this service archived, or may have archived (cs#1040: the record is written before
	// the archive and kept when its outcome is unknown), is read first, because any status write on
	// an ARCHIVED campaign un-archives it. ACTIVATE fails closed: refused unless LinkedIn reports a
	// status other than ARCHIVED. PAUSE stops spend, so it is never blocked: on a campaign LinkedIn
	// reports ARCHIVED (already not serving) it sends nothing, and otherwise it pauses as usual.
	if !linkedInAdopted(campaign) && model.LinkedInArchivedAt(campaign.Result) != "" {
		current, rerr := client.GetCampaignSettings(ctx, campaign.PlatformCampaignID)
		var status string
		if rerr == nil && current != nil && current.Status != nil {
			status = *current.Status
		}
		switch {
		case liStatus == linkedin.StatusActive && rerr != nil:
			rerr = fmt.Errorf("toggle linkedin campaign status: read the archived campaign: %w (nothing was changed)", rerr)
			if linkedinConnectionDefect(rerr) {
				return res.systemScoped(linkedinExpiry(rerr))
			}
			return rerr
		case liStatus == linkedin.StatusActive && (status == "" || status == linkedin.StatusArchived):
			return fmt.Errorf("toggle linkedin campaign status: campaign %s reports status %q: %w", campaign.PlatformCampaignID, status, domain.ErrLinkedInArchivedActivate)
		case liStatus == linkedin.StatusPaused && status == linkedin.StatusArchived:
			slog.InfoContext(ctx, "linkedin campaign pause sends nothing: the campaign is ARCHIVED and not serving",
				"project_id", projectID, "platform_campaign_id", campaign.PlatformCampaignID)
			return nil
		}
	}
	update := client.UpdateCampaignAndCreativesStatus
	if linkedInAdopted(campaign) {
		update = client.UpdateCampaignStatus
	}
	// Deliberate per-creative pauses made through toggle-linkedin-creative-status (cs#982) survive a
	// campaign resume, as Reddit's and Meta's do: ACTIVATE leaves each held creative as it is, after
	// reading LinkedIn to prove it is not ACTIVE (fail closed), and lifts the rest. The record is
	// honoured whatever LINKEDIN_ADS_CREATIVE_STATUS_ENABLED says. A PAUSE cascades to every
	// creative as always.
	if liStatus == linkedin.StatusActive {
		if held := linkedInHeldCreatives(campaign); len(held) > 0 {
			slog.InfoContext(ctx, "linkedin campaign activate leaves its deliberately paused creatives paused",
				"project_id", projectID, "platform_campaign_id", campaign.PlatformCampaignID, "held_creatives", len(held))
			update = func(ctx context.Context, campaignID, _ string) error {
				err := client.ActivateCampaignAndCreativesHolding(ctx, campaignID, held)
				if mapped := linkedInHeldActivateErr(err); mapped != nil {
					return mapped
				}
				return err
			}
		}
	}
	if uerr := update(ctx, campaign.PlatformCampaignID, liStatus); uerr != nil {
		// A held creative ACTIVE on LinkedIn, or every creative held (cs#982): decided by reads
		// before any write, so nothing changed.
		if errors.Is(uerr, domain.ErrLinkedInHeldCreativeActive) || errors.Is(uerr, domain.ErrLinkedInAllCreativesHeld) {
			return uerr
		}
		// An activate refused up front because the campaign has no servable creatives is a
		// local/state error (the platform mutation never ran), so classify it as
		// ErrCampaignNotProvisioned → 409, not the default 503. Mirrors reddit/meta.
		if linkedin.IsNotServable(uerr) {
			return fmt.Errorf("%w: %s", domain.ErrCampaignNotProvisioned, uerr.Error())
		}
		// UNCONFIRMED IS CHECKED BEFORE EXPIRY, and the order is load-bearing.
		//
		// The cascade is multi-step, so a credential can die BETWEEN steps: on PAUSE the
		// campaign is flipped first and the creatives second, so a 401 on a creative
		// arrives as a partialCascadeError whose Unwrap exposes the inner expiry. An
		// expiry-first check therefore matched a state in which delivery had ALREADY been
		// stopped and reported only "reconnect the connection" — the caller re-authorizes,
		// retries, and never learns the tree is half-applied. (Since createOutcomeAmbiguous
		// now classifies a 401 on a mutating request as ambiguous, the same masking would
		// also hit a lone campaign-step 401.)
		//
		// Both signals are true, so the question is which one a caller can act on, and
		// only one of them is perishable. "Verify the platform state before retrying"
		// describes a partial effect that persists whether or not the credential is ever
		// repaired; "reconnect" is a precondition the caller rediscovers on its very next
		// call, and it is not lost — unconfirmedToggleError wraps uerr, so
		// errors.Is(err, ErrCredentialsExpired) still answers true and the service layer
		// can report both. Ordering it the other way is what dropped a signal outright.
		//
		// A PRE-SEND expiry (an expired refresh token, a rejected token exchange) is NOT
		// unconfirmed — nothing was sent, nothing was applied — so it falls through to the
		// expiry arm below and keeps answering "reconnect", unchanged.
		if linkedin.IsOutcomeUnconfirmed(uerr) {
			return &unconfirmedToggleError{err: uerr}
		}
		// An expiry that applied NOTHING upstream: surface it as an actionable connection
		// defect rather than an opaque upstream failure. Everything reaching here is either
		// pre-send (the credential failed closed before a request) or a non-mutating 401 —
		// the ambiguous arm above already claimed every expiry that may have changed
		// platform state, so this arm is now exactly the "nothing was applied" case.
		if linkedinConnectionDefect(uerr) {
			return res.systemScoped(linkedinExpiry(uerr))
		}
		return uerr
	}
	return nil
}

// resolveLinkedInCredentials fetches the project's LinkedIn connection and validates it is
// usable, tagging each defect with domain.ErrConnectionNotUsable plus a reason sentinel so the
// endpoint stops answering from the 503 default arm.
//
// The status the caller ends up with depends on WHOSE row was defective, which is what the
// deferred systemScoped below decides: a project-owned row answers 409 ("repair your
// connection"), while an LF system fallback row additionally carries
// domain.ErrSystemConnectionNotUsable and answers 500 — the project cannot repair a row it does
// not own, so sending them to fix it would be sending them somewhere they cannot succeed.
//
// Mirrors resolveMetaCredentials, deliberately and structurally — including the `conn := res`
// binding the defer closes over, for the reason meta.go records: every not-usable return sets
// the named return to nil, and systemScoped is a no-op on a nil receiver, so reading the named
// return would silently drop system-row attribution from exactly the errors that need it.
//
// Before this existed LinkedIn repeated four inline connection checks (inactive status,
// credential decode, incomplete credentials, missing account id) across the two synchronous
// callers below, each with bare errors that fell through to 503 — "transient, retry later" for
// defects no retry can fix. No amount of retrying repairs a credential blob that is not valid
// JSON. Four CHECKS, two CALLERS: Dispatch was a third inline site but never reached that 503
// mapping, because campaign create is asynchronous.
//
// Dispatch calls it too (LFXV2-3196 scoped it to toggle and metrics; the create path joined
// later). The helper still returns PLAIN classified errors: Dispatch wraps them in notCreated()
// itself to release the dispatch claim, so the helper never has to know which caller it has —
// the same split Meta, X and Microsoft draw between their shared validator and create.
//
// resolveCreds selects the credential entry point (see credsResolver): discovery is governed by
// the forced-system flag; an operation on an existing campaign resolves the account that
// campaign was CREATED under (linkedInCreationAccountID), which is the LF system account for a
// campaign created while the flag was on.
func (d *LinkedInDispatcher) resolveLinkedInCredentials(ctx context.Context, projectID string, platform model.Provider, resolveCreds credsResolver) (res *resolved, creds linkedinCreds, err error) {
	res, err = resolveCreds(ctx, projectID, platform)
	if err != nil {
		return nil, linkedinCreds{}, err
	}
	conn := res
	defer func() { err = conn.systemScoped(err) }()

	if res.status != model.StatusActive {
		return nil, linkedinCreds{}, fmt.Errorf("%w: %w: linkedin connection for project %s is %s, not active",
			domain.ErrConnectionNotUsable, domain.ErrConnectionInactive, projectID, res.status)
	}
	if uerr := json.Unmarshal(res.plaintext, &creds); uerr != nil {
		// The cause is DROPPED rather than wrapped, same as meta, and for the qualified
		// reason set out in full at resolveMetaCredentials: it is the only value here
		// derived from the DECRYPTED blob. Today's stdlib happens not to quote the
		// offending bytes for a struct of string fields, but that is a behaviour rather
		// than a documented guarantee and it does not hold for every field type. Dropping
		// the cause removes the class instead of resting on it, and costs nothing — the
		// sentinel already names the only actionable remedy.
		return nil, linkedinCreds{}, fmt.Errorf("%w: %w: linkedin credentials for project %s are not valid JSON",
			domain.ErrConnectionNotUsable, domain.ErrCredentialsUndecodable, projectID)
	}
	// Trimmed ONCE, here, and the trimmed value is what both callers receive. An earlier
	// revision trimmed only for the empty check and returned the raw token, so ToggleStatus
	// passed a whitespace-padded token to NewClient while ReadMetrics trimmed it again — the
	// same credential accepted on one path and rejected upstream on the other, surfacing as a
	// retryable 503 for a token that will never work. Trimming at the single point that
	// validates it makes the two callers structurally unable to disagree.
	creds.AccessToken = strings.TrimSpace(creds.AccessToken)
	if creds.AccessToken == "" {
		return nil, linkedinCreds{}, fmt.Errorf("%w: %w: linkedin credentials are incomplete (need accessToken)",
			domain.ErrConnectionNotUsable, domain.ErrCredentialsIncomplete)
	}
	if strings.TrimSpace(res.accountID) == "" {
		// Unlike meta's metrics path, LinkedIn DOES need the account id here: its client is
		// constructed with a RuntimeConfig naming the account, so an empty one cannot reach
		// the platform at all. Tagged so the reason token names the missing CHOICE rather
		// than surfacing as an unclassified failure with no path to completion.
		// creds is returned ALONGSIDE the error, not discarded. By this point the credential
		// has passed every other check, and the discovery path needs exactly that: a valid
		// token on a connection that has chosen no account. Returning it lets discovery
		// reuse this one validation instead of re-decrypting and re-validating, which is
		// what would let the two paths drift. Every dispatch caller checks err first and so
		// cannot observe the value.
		return res, creds, fmt.Errorf("%w: %w: linkedin connection for project %s has no account id",
			domain.ErrConnectionNotUsable, domain.ErrAccountNotSelected, projectID)
	}
	return res, creds, nil
}

// linkedInMissingOrgIDRefusal is Dispatch's refusal for a connection with no org id, worded
// for the row Dispatch actually READ. With forcing off, a project with no LinkedIn row of its
// own is served from the LF system fallback, and the org id it lacks is then the system row's:
// naming "this project's" connection would send the operator to repair a connection the
// project does not have, while the row that needs the fix belongs to LF. res.isFromSystem() is
// the same provenance systemScoped reads for the connection-class defects, and the two
// sentence heads are the ones DispatchFailureMessage uses for those classes (issue #208), so a
// missing org id reads like every other connection fault on the same row.
//
// It stays a PreflightRefusal rather than an ErrConnectionNotUsable classification: the job
// result copies it verbatim, which keeps "org id" in the sentence, and every value in it is a
// service-owned constant. Raised before any request, so the caller wraps it in notCreated().
func linkedInMissingOrgIDRefusal(res *resolved) error {
	if res.isFromSystem() {
		return domain.PreflightRefusalf("the LF system %s connection is missing its org id; nothing was sent", model.ProviderLinkedInAds)
	}
	return domain.PreflightRefusalf("this project's %s connection is missing its org id; nothing was sent", model.ProviderLinkedInAds)
}

// resolveLinkedInDiscoveryCredentials is resolveLinkedInCredentials WITHOUT the account-id
// requirement, and that omission is the entire point.
//
// Account discovery exists to answer "which ad account should this connection use?", so
// demanding one would make the endpoint reachable only by connections that no longer need
// it — the account-less connection it is meant to rescue is exactly the one it would refuse.
// Meta's discovery path draws the same distinction for the same reason; see
// resolveMetaDiscoveryClient.
//
// Every OTHER check is shared with the TOGGLE and METRICS paths by calling through to
// resolveLinkedInCredentials and treating only the account-not-selected outcome as acceptable.
// Duplicating the status/decode/token validation instead would let those drift, so a credential
// rejected at toggle could be accepted here — the failure mode that makes a discovery endpoint
// actively misleading rather than merely permissive.
//
// Shared with Dispatch too, which calls resolveLinkedInCredentials for its connection checks.
// Before it did, Dispatch validated inline and the two drifted: it sent an untrimmed access
// token while this resolver trimmed it, so a padded credential listed accounts here and failed
// on create. Sharing the code is what now keeps discovery and create from disagreeing.
//
// It returns the *resolved alongside the credentials so this endpoint can name the
// connection (and attribute a defect to the LF SYSTEM row) exactly as the create,
// toggle and metrics paths do. Account discovery is a SETUP-time call, so it is one of
// the likeliest places to meet an expired system credential — the one path that must
// not answer with a generic label.
func (d *LinkedInDispatcher) resolveLinkedInDiscoveryCredentials(ctx context.Context, projectID string, platform model.Provider) (*resolved, linkedinCreds, error) {
	res, creds, err := d.resolveLinkedInCredentials(ctx, projectID, platform, d.creds.resolve)
	switch {
	case err == nil:
		return res, creds, nil
	case errors.Is(err, domain.ErrAccountNotSelected):
		// The one error this endpoint exists to serve: everything about the connection is
		// valid except the choice this call is meant to inform. The resolver returns the
		// validated credential alongside that error precisely so discovery can proceed
		// without re-decrypting or re-validating anything.
		return res, creds, nil
	default:
		// Any other failure is a real defect in the connection and must propagate with its
		// sentinel intact, so the endpoint's 400-vs-503 mapping stays pinned to the same
		// sentinels the dispatch path answers with.
		return nil, linkedinCreds{}, err
	}
}

// resolveLinkedInOwnedDiscoveryCredentials is resolveLinkedInDiscoveryCredentials WITHOUT the
// LF system fallback, for the connection test (VerifyAccountOrg). It served the monitor read too
// until #581 made that read campaign-scoped (resolveLinkedInMonitorCredentials); round-16 review's
// refusal of the fallback still stands for the connection test, which verifies the project's own
// pairing and has nothing to verify on a project with no row.
//
// It reuses resolveLinkedInCredentials, the same validation resolveLinkedInDiscoveryCredentials
// itself calls, but bound to d.creds.resolveOwned instead of d.creds.resolve — so a project with
// no LinkedIn connection of its own gets domain.ErrNotFound (via noOwnConnection) instead of a
// credential borrowed from the shared LF system row.
func (d *LinkedInDispatcher) resolveLinkedInOwnedDiscoveryCredentials(ctx context.Context, projectID string, platform model.Provider) (*resolved, linkedinCreds, error) {
	res, creds, err := d.resolveLinkedInCredentials(ctx, projectID, platform, d.creds.resolveOwned)
	switch {
	case err == nil:
		return res, creds, nil
	case errors.Is(err, domain.ErrAccountNotSelected):
		return res, creds, nil
	default:
		return nil, linkedinCreds{}, err
	}
}

// ListAccounts discovers the ad accounts reachable via the project's stored, encrypted
// LinkedIn connection credential, returning the bare numeric account id the connection's
// account_id takes verbatim, plus a display label.
//
// It satisfies the service-side AccountLister interface, which Orchestrator.ReadAccounts
// type-asserts on the dispatcher for the requested platform. It deliberately does NOT
// require an account id to be selected — see resolveLinkedInDiscoveryCredentials.
func (d *LinkedInDispatcher) ListAccounts(ctx context.Context, projectID string, platform model.Provider) ([]model.AccessibleAccount, error) {
	res, creds, err := d.resolveLinkedInDiscoveryCredentials(ctx, projectID, platform)
	if err != nil {
		return nil, err
	}
	// With account selection on (#581), the LF system row answers with the accounts a create may
	// name — its own and its grants — instead of everything its token reaches. No LinkedIn call.
	if res.isFromSystem() && linkedinAccountSelectionEnabled() {
		return linkedInGrantAccounts(res), nil
	}
	// RuntimeConfig is left ZERO: the accounts finder asks what the TOKEN reaches, so
	// scoping the client to one of the answers would narrow the response to a subset of
	// the question. Same rationale as meta's zero AccountConfig.
	client := linkedin.NewClient(linkedinCredentials(creds, linkedinConnectionLabel(res), linkedinConnID(res)), linkedin.RuntimeConfig{}, d.opts...)
	adAccounts, lerr := client.ListAdAccounts(ctx)
	if lerr != nil {
		// systemScoped like the other three paths, so an expired LF SYSTEM credential is
		// attributed to the row that actually owns it.
		return nil, res.systemScoped(linkedinExpiry(lerr))
	}
	// make(..., 0, n), never nil: a token that legitimately reaches zero ad accounts is an
	// empty ANSWER, not an error, and Orchestrator.ReadAccounts rejects a nil result as a
	// contract violation precisely so empty keeps its meaning.
	accounts := make([]model.AccessibleAccount, 0, len(adAccounts))
	for _, a := range adAccounts {
		accounts = append(accounts, model.AccessibleAccount{ID: a.ID, Label: linkedInAccountLabel(a)})
	}
	return accounts, nil
}

// requireLinkedInManagedAccount proves the caller-supplied accountID is the one THIS
// project's own connection is bound to, and returns it trimmed.
//
// A connection stores exactly one account: `account_id TEXT NOT NULL` on every
// provider table, with one LIVE row per project — a unique index on `(project_id)`
// partial to `WHERE status <> 'deleted'` (migration 000001, the sole authority;
// docs/channel-connections-schema.md renders it as a flat UNIQUE and is stale on
// that detail). So a request naming any OTHER account is a
// request mismatch and must not be served. Mirrors reddit.go's resolveMonitorClient,
// which has made this check since round-18 review; the property it relies on is the
// shared schema's, not a Reddit quirk.
//
// Refusing the LF system fallback (resolveLinkedInOwnedDiscoveryCredentials) is NOT a
// substitute for this check and does not make it redundant. That fallback is about WHOSE
// CREDENTIAL is used; this is about WHICH ACCOUNT the request named. A project with its
// own active connection passes the fallback check and can still name a sibling project's
// account — and one LinkedIn token reaches several ad accounts (that is exactly what
// ListAccounts enumerates), so the token is not the boundary either.
//
// LinkedIn is the platform where this is LIVE rather than defensive: it genuinely runs
// several ad accounts across foundations (tlf and lf-events are two of them), so a project
// naming another project's account is a real, reachable request and this is what refuses
// it. Meta, Reddit and X share one LF account, where the same check is defensive — see
// requireMetaManagedAccount — and Microsoft's tenancy is not yet recorded. Per-platform
// tenancy is documented in docs/architecture.md ("Account Tenancy" and "Current Platform
// Accounts"), which is the authority for it.
//
// The empty case is kept DISTINCT from the mismatch rather than folded into it. An empty
// stored account means the operator has not finished setting the connection up, whose
// remedy is "pick an account"; a mismatch means the request is wrong and the stored
// connection is fine. ErrConnectionNotUsable+ErrAccountNotSelected is the pair
// unusableConnectionReason already reports as "account_not_selected", matching
// requireMetaAccountID. Reddit can treat this as a plain equality check because its
// resolver already refused an empty stored account upstream;
// resolveLinkedInOwnedDiscoveryCredentials deliberately does NOT — it returns success on
// ErrAccountNotSelected so VerifyAccountOrg can report a half-configured pairing itself —
// so this helper has to handle the empty case rather than assume it away.
func requireLinkedInManagedAccount(res *resolved, projectID, accountID string) (string, error) {
	stored := strings.TrimSpace(res.accountID)
	if stored == "" {
		return "", res.systemScoped(fmt.Errorf("%w: %w: linkedin connection for project %s has no account id selected",
			domain.ErrConnectionNotUsable, domain.ErrAccountNotSelected, projectID))
	}
	want := strings.TrimSpace(accountID)
	if want != stored {
		// ErrAccountNotManagedByConnection, not ErrConnectionNotUsable: the stored
		// connection is usable, the REQUEST named a different account. The latter's
		// classification tells the operator to check that the credential is active and
		// valid, which is the wrong remedy for a request mismatch.
		return "", fmt.Errorf("%w: linkedin connection for project %s resolves to account %s, not the requested account %s",
			domain.ErrAccountNotManagedByConnection, projectID, stored, want)
	}
	// Plain trimmed equality is correct here, unlike Meta's, which must compare through
	// matchesAccount: a LinkedIn account id has ONE form. accountIDRE is `^[0-9]+$` with
	// no optional prefix, so a stored row and a request cannot be equivalent-but-unequal
	// the way "777" and "act_777" are, and there is no equivalence class to normalise.
	// Returning the stored value is likewise safe because both forms are identical once
	// trimmed. Do not add prefix handling here by symmetry with meta.go.
	return stored, nil
}

// ListAccountCampaignMetrics reads every ACTIVE/PAUSED campaign on accountID plus an
// account-wide Ad Analytics pivot=CAMPAIGN read over the trailing `days` days, ported from
// lfx-self-serve's linkedin-ads.service.ts (getLinkedInAnalytics). accountID is the bare
// numeric LinkedIn ad account id (the same form ListAccounts returns and
// AccountConfig.AccountID persists) — NOT a URN.
//
// It satisfies the service-side AccountMetricsReader interface, which Orchestrator
// type-asserts on the dispatcher for the requested platform.
//
// Trust boundary (round-16 review, fixed): resolveLinkedInOwnedDiscoveryCredentials refuses the
// LF system fallback entirely, so a project with no LinkedIn connection of its own gets a 404
// instead of a read served from a credential that could reach another project's data. See that
// resolver's doc comment, and GoogleAdsDispatcher.ListAccountCampaignMetrics
// (internal/dispatch/googleads.go) for the shared rationale.
func (d *LinkedInDispatcher) ListAccountCampaignMetrics(ctx context.Context, projectID string, platform model.Provider, accountID string, days int) ([]model.AccountCampaignMetrics, error) {
	read, err := d.ReadAccountMonitor(ctx, projectID, platform, accountID, days)
	if err != nil {
		return nil, err
	}
	return read.Rows, nil
}

var _ service.AccountMonitorReader = (*LinkedInDispatcher)(nil)

// linkedinMonitorCreativesEnabled reports whether this deployment opted in to the account
// monitor's creative counts (#693), which feed the HIGH "No ad creatives" item. Read per call so it
// flips without a rebuild. Off by default: the creatives finder's campaign attribution has not
// been confirmed by a live monitor read.
func linkedinMonitorCreativesEnabled() bool {
	return os.Getenv(constants.EnvLinkedInAdsMonitorCreativesEnabled) == "true"
}

// linkedinReachEnabled reports whether this deployment reads LinkedIn reach and frequency (#931):
// one more best-effort Ad Analytics call on the account monitor and the per-creative read. Off
// unless set to exactly "true".
func linkedinReachEnabled() bool {
	return os.Getenv(constants.EnvLinkedInAdsReachEnabled) == "true"
}

// linkedinMemberMetricsEnabled reports whether this deployment reads LinkedIn member-profile
// follows and clicks (#1008): one more best-effort Ad Analytics call on the account monitor and the
// per-creative read. Off unless set to exactly "true".
func linkedinMemberMetricsEnabled() bool {
	return os.Getenv(constants.EnvLinkedInAdsMemberMetricsEnabled) == "true"
}

// ReadAccountMonitor implements service.AccountMonitorReader: ListAccountCampaignMetrics' read
// (the body of both, with every guard described above), plus the currency the amounts are in,
// from the budgets' currencyCode in the same campaign list — no extra call. Spend is
// costInLocalCurrency, so it is the account's own code on any account; absent when the budgets do
// not agree on one: see linkedin.Client.ListAccountCampaignsWithCurrency.
func (d *LinkedInDispatcher) ReadAccountMonitor(ctx context.Context, projectID string, platform model.Provider, accountID string, days int) (*model.AccountMonitorRead, error) {
	// Validated up front, before any credential is resolved — mirrors googleads.ValidateCustomerID's
	// ordering (internal/dispatch/googleads.go): an unauthenticated malformed-id caller should never
	// cost a credential decrypt. The Goa design layer's Pattern already rejects a malformed id at
	// the HTTP boundary, but this dispatcher method is also reachable directly (e.g. tests or a
	// future non-HTTP caller), so it re-checks rather than trusting the caller.
	if err := linkedin.ValidateAccountID(accountID); err != nil {
		return nil, fmt.Errorf("%w: %w", domain.ErrAccountIDMalformed, err)
	}
	if err := validateMonitorDays(days); err != nil {
		return nil, err
	}
	res, creds, scopedAccountID, err := d.resolveLinkedInMonitorCredentials(ctx, projectID, platform, accountID)
	if err != nil {
		return nil, err
	}
	// RuntimeConfig is left ZERO, same rationale as ListAccounts: the monitor read is scoped
	// to accountID by the platform-client call itself, not by the client's own AccountConfig.
	client := linkedin.NewClient(linkedinCredentials(creds, linkedinConnectionLabel(res), linkedinConnID(res)), linkedin.RuntimeConfig{}, d.opts...)
	rows, currency, totals, lerr := client.ListAccountCampaignsWithTotals(ctx, scopedAccountID, days)
	if lerr != nil {
		// Defense in depth only, mirroring reddit.go's equivalent remap: reachable if
		// ListAccountCampaigns' own shape check ever diverges from ValidateAccountID's above it.
		if errors.Is(lerr, linkedin.ErrInvalidAccountID) {
			return nil, fmt.Errorf("%w: %w", domain.ErrAccountIDMalformed, lerr)
		}
		return nil, res.systemScoped(linkedinExpiry(lerr))
	}
	if linkedinMonitorCreativesEnabled() {
		client.FillCreativeCounts(ctx, scopedAccountID, rows)
	}
	if linkedinReachEnabled() {
		client.FillAccountReach(ctx, scopedAccountID, rows)
	}
	if linkedinMemberMetricsEnabled() {
		client.FillAccountMemberCounts(ctx, scopedAccountID, rows)
	}
	out := make([]model.AccountCampaignMetrics, 0, len(rows))
	for _, r := range rows {
		out = append(out, model.AccountCampaignMetrics{
			PlatformCampaignID: r.CampaignID,
			Name:               r.Name,
			Status:             r.Status,
			Spend:              r.Spend, // costInLocalCurrency: the account's currency, as the budgets are
			PacingUnknown:      r.PacingUnknown,
			Impressions:        r.Impressions,
			Clicks:             r.Clicks,
			Ctr:                r.Ctr,
			Conversions:        r.Conversions,
			BudgetDay:          r.DailyBudget,
			TotalBudget:        r.TotalBudget,
			StartDate:          r.StartDate,
			EndDate:            r.EndDate,
			SpendBeforeWindow:  r.SpendBeforeWindow,
			CreativeCount:      r.CreativeCount,
			CreativeReview:     r.CreativeReview,
			Leads:              r.Leads,
			LeadFormOpens:      r.LeadFormOpens,
			Engagement:         r.Engagement,
			FetchFailed:        r.FetchFailed,
			FailureClass:       r.FailureClass,
		})
	}
	// totals is the account's whole delivery, campaigns outside the ACTIVE/PAUSED list included
	// (#784); the orchestrator publishes it on the account-wide read only.
	return &model.AccountMonitorRead{Rows: out, Currency: currency, AccountTotals: totals}, nil
}

var _ service.AccountCurrencyReader = (*LinkedInDispatcher)(nil)

// ReadAccountCurrency implements service.AccountCurrencyReader: the ad account's own currency
// (linkedin.Client.AccountCurrency), which the account-wide monitor reads only when no listed
// campaign's budget names one, so its whole-account totals (#784) still carry a currency. Same
// guards and credential as ReadAccountMonitor.
func (d *LinkedInDispatcher) ReadAccountCurrency(ctx context.Context, projectID string, platform model.Provider, accountID string) (string, error) {
	if linkedin.ValidateAccountID(accountID) != nil {
		// Not the validator's error, which quotes the id: the orchestrator logs this read's
		// error, and the monitor's logs leave account ids out.
		return "", fmt.Errorf("%w: %w", domain.ErrAccountIDMalformed, linkedin.ErrInvalidAccountID)
	}
	res, creds, scopedAccountID, err := d.resolveLinkedInMonitorCredentials(ctx, projectID, platform, accountID)
	if err != nil {
		return "", err
	}
	client := linkedin.NewClient(linkedinCredentials(creds, linkedinConnectionLabel(res), linkedinConnID(res)), linkedin.RuntimeConfig{}, d.opts...)
	currency, cerr := client.AccountCurrency(ctx, scopedAccountID)
	if cerr != nil {
		return "", res.systemScoped(linkedinExpiry(cerr))
	}
	return currency, nil
}

// resolveLinkedInMonitorCredentials resolves the credential for the account-monitor read of
// accountID (#581), and returns accountID trimmed once it is proven to be the resolved account.
//
// It follows Google Ads' monitor (resolveGoogleAdsMonitorClient, #591): resolveExisting with
// accountID as the creation account, so the project's own connection serves it when that is
// configured for accountID, and otherwise the LF system row when accountID is the row's default
// account or one of its grants (a grant-scoped copy). That is what lets a project creating
// through the system row — tlf, an event child, any project that disconnected — monitor its own
// campaigns, which the round-16 refusal of the fallback (resolveLinkedInOwnedDiscoveryCredentials)
// made impossible. The refusal predates the monitor's campaign scope: LinkedIn now implements
// service.AccountMonitorScoper, so the orchestrator reduces the read to this project's recorded
// campaigns before anything leaves the service, and refuses a recorded campaign from another
// account.
//
// Two rules are kept from the refusal. The LF system credential reads only an account the row is
// configured for (its default or a grant): resolveExisting hands back the fallback row when
// nothing matches, and that token reaches more accounts than the grant list, so that case keeps
// the no-connection 404. And a project's OWN connection reads only its own account
// (requireLinkedInManagedAccount): naming any other account is the request mismatch it was.
func (d *LinkedInDispatcher) resolveLinkedInMonitorCredentials(ctx context.Context, projectID string, platform model.Provider, accountID string) (*resolved, linkedinCreds, string, error) {
	res, creds, err := d.resolveLinkedInCredentials(ctx, projectID, platform, d.creds.existingResolver(accountID))
	switch {
	case err == nil:
	case errors.Is(err, domain.ErrAccountNotSelected) && res != nil:
		// An own row with no account selected: requireLinkedInManagedAccount names that state
		// below, as it did before #581.
	default:
		return nil, linkedinCreds{}, "", err
	}
	if res.fromSystem && !matchesAccount(res.accountID, accountID) {
		return nil, linkedinCreds{}, "", noOwnConnection(projectID, platform)
	}
	// The guard's trimmed return is what flows onward, not the caller's raw value: one validated
	// value, used once.
	scoped, aerr := requireLinkedInManagedAccount(res, projectID, accountID)
	if aerr != nil {
		return nil, linkedinCreds{}, "", aerr
	}
	return res, creds, scoped, nil
}

// VerifyAccountOrg cross-checks a project's stored LinkedIn connection against LinkedIn's own
// record of which organization the connection's configured account advertises on behalf of.
//
// It satisfies the service-side OrgReferenceVerifier interface, type-asserted by
// Orchestrator.VerifyAccountOrg for use by the connection-test endpoint. This is a per-project
// READ, the same class of call as ListAccountCampaignMetrics — it must never answer with
// another tenant's pairing — so it resolves via resolveLinkedInOwnedDiscoveryCredentials
// (d.creds.resolveOwned), NOT d.creds.resolve: the forced-system fallback that create/toggle
// use is a create-time convenience, and honoring it here would let a connection-test on a
// project with no LinkedIn connection of its own silently verify the LF SYSTEM row's pairing
// instead of reporting that the project has nothing to test. Every resolution/decode/status
// failure below is a real, non-nil error — see the OrgReferenceVerifier doc comment for why
// that is distinct from VerifyAccountOrgReference's own inconclusive-vs-confirmed nil.
func (d *LinkedInDispatcher) VerifyAccountOrg(ctx context.Context, projectID string, platform model.Provider) error {
	res, creds, err := d.resolveLinkedInOwnedDiscoveryCredentials(ctx, projectID, platform)
	if err != nil {
		return err
	}

	// A half-configured pairing FAILS the connection test rather than reporting "nothing to
	// cross-check yet" — deliberately, and differently from how brief.go treats
	// ErrAccountNotSelected as a recoverable setup state. The two answer different questions.
	// brief.go asks "can this request proceed?", where "pick an account first" is the right
	// remedy. The connection test asks "will campaign creation on this connection succeed?",
	// and with either id absent the answer is already no: Dispatch refuses the identical
	// condition a few hundred lines above, and targeting.go cannot bind an account or build an
	// organization URN from an empty value. Answering OK: true here would report a connection
	// that cannot create a campaign as healthy — the exact failure class this verification
	// exists to close. The client applies the same guard independently (see
	// VerifyAccountOrgReference), so the verdict does not depend on which layer sees it first.
	// API-created rows always carry both ids (design/connection.go requires them on create and
	// update); the rows this can fire for are bootstrap-seeded and legacy migration rows, which
	// is precisely where a silent OK: true would hide a real misconfiguration.
	orgID := strings.TrimSpace(res.providerConfig["org_id"])
	accountID := strings.TrimSpace(res.accountID)
	if accountID == "" || orgID == "" {
		// Tagged as a confirmed verdict so the service arm echoes this sentence rather than
		// the fixed fallback text. It is a verdict in exactly the sense that sentinel means:
		// decided from stored configuration alone, phrased by this service, and naming the
		// field an operator has to repair.
		return confirmedOrgVerdict(fmt.Errorf("linkedin connection for project %s is missing account id or org id", projectID))
	}

	client := linkedin.NewClient(linkedinCredentials(creds, linkedinConnectionLabel(res), linkedinConnID(res)), linkedin.RuntimeConfig{}, d.opts...)
	if verr := client.VerifyAccountOrgReference(ctx, accountID, orgID); verr != nil {
		// The inconclusive outcome is converted HERE, in the only layer that knows both the
		// service's contract and this client's types — so internal/service classifies it
		// without importing internal/platform/linkedin, the arrangement the package doc
		// describes and the one ErrConnectionNotUsable already uses.
		//
		// The original chain is deliberately DROPPED rather than wrapped. It can render the
		// full discovery request URL, pagination cursor included, and a chain that must not
		// be printed is a redaction obligation handed to every future caller. Replacing it
		// with SafeInconclusiveDetail's fixed classification makes the resulting error safe
		// to log verbatim, which is a property, not a convention to remember.
		if errors.Is(verr, linkedin.ErrOrgVerificationInconclusive) {
			return fmt.Errorf("%w: %s", domain.ErrOrgVerificationInconclusive, linkedin.SafeInconclusiveDetail(verr))
		}
		// LinkedIn refused the discovery request itself for a reason that is about the
		// REQUEST, not this connection (a non-429, non-403 4xx: a malformed request, or a
		// path that has moved). Nothing on the stored connection is at fault and nothing on
		// it can be repaired, so this takes the service-defect path — a typed 500 whose log
		// line says the connection needs no repair — instead of failing the operator's
		// test and sending them to audit correct fields.
		// ErrServiceDefect selects the status; domain.ErrAccountDiscoveryRejected travels
		// alongside it as the reason token, the arrangement that sentinel's doc requires and
		// that linkedinExpiry's ErrTokenRequestRejected arm already follows — without it the
		// operator log reads reason=unclassified for a defect this service owns.
		if errors.Is(verr, linkedin.ErrAccountDiscoveryRejected) {
			return fmt.Errorf("%w: %w: %w", domain.ErrServiceDefect, domain.ErrAccountDiscoveryRejected, verr)
		}
		verr = res.systemScoped(linkedinExpiry(verr))
		// The CONFIRMED verdicts get the matching domain tag, for the mirror-image reason:
		// the service arm echoes the error text into the operator-visible message, which is
		// only ever safe for a verdict this side phrased. Tagging is additive and adds no
		// text — the client's sentence is already the whole value, and rendering a second
		// sentinel sentence next to the service's own prefix would only make the line worse.
		// Errors that are neither inconclusive nor confirmed (the credential escapes, which
		// linkedinExpiry has just classified) pass through untagged and are classified by
		// their own sentinels upstream.
		if errors.Is(verr, linkedin.ErrOrgVerificationFailed) {
			return confirmedOrgVerdict(verr)
		}
		return verr
	}
	return nil
}

// confirmedOrgVerdict attaches domain.ErrOrgVerificationFailed to err without changing the
// text err renders.
//
// fmt.Errorf("%w: %w", domain.ErrOrgVerificationFailed, err) would prepend the sentinel's own
// sentence, which the service arm then renders a third time alongside its own prefix; and
// errors.Join concatenates with a newline, which is worse in a single-line API message. The
// tag exists to be MATCHED, not read, so Error() forwards and Is() answers for the sentinel.
type confirmedOrgVerdictError struct{ err error }

func (e *confirmedOrgVerdictError) Error() string { return e.err.Error() }
func (e *confirmedOrgVerdictError) Unwrap() error { return e.err }
func (e *confirmedOrgVerdictError) Is(target error) bool {
	return target == domain.ErrOrgVerificationFailed
}

func confirmedOrgVerdict(err error) error { return &confirmedOrgVerdictError{err: err} }

// linkedInAccountLabel builds the string a picker shows for one ad account.
//
// It never returns "" for an account carrying any identifying information: an account with
// no name falls back to its id, because a blank row in a picker is unpickable and the id is
// what actually gets stored.
//
// Everything that decides whether the account can actually be USED is rendered, because a
// lifecycle status alone does not answer it. LinkedIn reports three independent things and
// the client carries a purpose-built rendering for each:
//
//   - StatusLabel() — a KNOWN-BAD lifecycle status, "" for ACTIVE/absent/unrecognized. An
//     empty label is not a claim the account is fine, only that this package has nothing to
//     say, so it is never rendered as reassurance.
//   - ServingHolds() — why an otherwise-ACTIVE account cannot serve. An account can be
//     ACTIVE and on BILLING_HOLD simultaneously; showing only the status would present it
//     as normal.
//   - Test — LinkedIn's immutable test-account flag. Test accounts never serve, never bill,
//     and auto-reject creatives, so a real campaign bound to one silently does nothing.
//     Surfaced rather than filtered: someone wiring up an integration is looking for
//     exactly this account.
//
// Currency rides along because budgets and bids are denominated in it and this client does
// no FX conversion — a picker offering a USD and a JPY account with the same number beside
// them is offering two very different things.
func linkedInAccountLabel(a linkedin.AdAccount) string {
	name := strings.TrimSpace(a.Name)
	if name == "" {
		name = a.ID
	}
	if c := strings.TrimSpace(a.Currency); c != "" {
		name += " [" + c + "]"
	}

	var notes []string
	if s := a.StatusLabel(); s != "" {
		notes = append(notes, s)
	}
	if a.Test {
		notes = append(notes, "TEST account — never serves")
	}
	notes = append(notes, a.ServingHolds()...)
	// Lifecycle and serving are INDEPENDENT, and only the first is a deny-list. StatusLabel()
	// returns "" for ACTIVE, absent AND unrecognized alike, so a silent status cannot be read
	// as a healthy one: an account whose lifecycle this package cannot vouch for still reports
	// servingStatuses ["RUNNABLE"], and would otherwise render EXACTLY like a good account —
	// the one answer a picker must never give, because the operator's next act is to bind a
	// paid campaign to it. Active() is what distinguishes "ACTIVE" from "not confirmed", so
	// qualify on it rather than on StatusLabel()'s emptiness.
	if !a.Active() && a.StatusLabel() == "" {
		notes = append(notes, "account status could not be confirmed")
	}
	// Servable() is an ALLOW-list: an absent or unrecognized servingStatuses is not evidence
	// the account can spend. Say so only when nothing above already explains it, so an
	// unrecognized hold is still visible rather than silently reading as fine.
	if len(notes) == 0 && !a.Servable() {
		notes = append(notes, "cannot currently serve")
	}
	if len(notes) > 0 {
		return name + " — " + strings.Join(notes, ", ")
	}
	return name
}

// ReadMetrics returns live campaign metrics from LinkedIn's Ad Analytics API for the
// given campaign during the specified time window. campaign is the persisted row;
// campaign.PlatformCampaignID is the BARE numeric LinkedIn campaign id (trailingID of
// the campaign URN, as persisted by campaignFromLinkedIn) — linkedin.GetCampaignMetrics
// builds the sponsoredCampaign/sponsoredAccount URNs the Ad Analytics finder requires.
func (d *LinkedInDispatcher) ReadMetrics(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, window model.MetricsWindow) (*model.CampaignMetrics, error) {
	if campaign.PlatformCampaignID == "" {
		return nil, fmt.Errorf("campaign has no platform campaign ID")
	}

	// Validated BEFORE credential resolution, and this order is load-bearing. An unsupported
	// window is a permanent 400 whatever the connection looks like, and it names the one thing
	// the caller can actually change. Resolving credentials first would answer a connection
	// error instead — since LFXV2-3196 that is a 409 for a project-owned row, or a 500 for an
	// unusable LF system fallback — sending the caller to repair a connection when the request
	// would still be rejected on the window. Same order as the X adapter (twitter.go).
	if werr := linkedin.ValidateMetricsWindow(window); werr != nil {
		return nil, fmt.Errorf("get campaign metrics from linkedin: %w", errors.Join(domain.ErrMetricsWindowUnsupported, werr))
	}

	res, creds, err := d.resolveLinkedInCredentials(ctx, projectID, platform, d.creds.existingResolver(linkedInCreationAccountID(campaign)))
	if err != nil {
		return nil, err
	}
	accountID := strings.TrimSpace(res.accountID)

	client := d.cachedLinkedInClient(projectID, platform, res, creds, accountID)

	// Prove the persisted campaign belongs to the account this read will be scoped to. The
	// Ad Analytics finder is scoped by the sponsoredAccount URN built from accountID below,
	// which is the project's CURRENT connection and may have been re-pointed since create;
	// querying the stored campaign id under a different account yields either an empty result
	// indistinguishable from genuinely zero activity, or ANOTHER campaign's numbers presented
	// as this campaign's measurement.
	if err := verifyLinkedInAccountMatch("read linkedin campaign metrics", campaign, accountID); err != nil {
		return nil, err
	}

	// Call GetCampaignMetrics with the bare campaign id and account id.
	metrics, err := client.GetCampaignMetrics(ctx, accountID, campaign.PlatformCampaignID, window)
	if err != nil {
		if errors.Is(err, linkedin.ErrUnsupportedWindow) {
			return nil, fmt.Errorf("get campaign metrics from linkedin: %w", errors.Join(domain.ErrMetricsWindowUnsupported, err))
		}
		// This is the path that produced the observed production 500: an expired token
		// made the monitor read fail with LinkedIn's bare 401, diagnosable only from the
		// server log. Surface it as a named, actionable connection defect instead.
		if linkedinConnectionDefect(err) {
			return nil, res.systemScoped(linkedinExpiry(err))
		}
		return nil, fmt.Errorf("get campaign metrics from linkedin: %w", err)
	}
	// CostMicros is costInLocalCurrency (#821), so the read names the account's currency; a
	// failed currency read leaves it absent and does not fail the metrics.
	metrics.Currency = linkedInCostCurrency(ctx, client, accountID, "metrics")

	return metrics, nil
}

// linkedInCostCurrencyTimeout bounds linkedInCostCurrency's ad account read, the 3s the service's
// own monitor currency reads take (accountCurrencyReadTimeout). A var only so a test can shorten
// it.
var linkedInCostCurrencyTimeout = 3 * time.Second

// linkedInCostCurrency is the ad account's currency for a read whose cost is
// costInLocalCurrency (#821), from the client's per-account memo (CachedAccountCurrency). "" when
// the read failed or named no well-formed code: the cost is still the account's own currency,
// and the caller publishes it without a code rather than failing a read that succeeded. The error
// is logged by class only: like the monitor's currency read, it never names the account.
func linkedInCostCurrency(ctx context.Context, client *linkedin.Client, accountID, read string) string {
	// Capped on its own, like the monitor's currency reads: the read it labels has already
	// succeeded, and a slow account read must not hold that answer for the rest of its budget.
	cctx, cancel := context.WithTimeout(ctx, linkedInCostCurrencyTimeout)
	defer cancel()
	code, err := client.CachedAccountCurrency(cctx, accountID)
	if err != nil {
		slog.WarnContext(ctx, "linkedin ad account currency read failed; cost published without a currency code",
			"read", read, "error", err.Error())
		return ""
	}
	return code
}

// linkedInCreationAccountID reports the sponsored ad account the campaign was CREATED
// under, or "" when the persisted result blob does not record it.
//
// Prefers the explicit accountId the create path now stamps (linkedin.CampaignResult), and
// falls back to the account segment of the linkedInUrl the blob has always carried — the
// create path builds that as ".../campaignmanager/accounts/<accountID>/campaigns[/<id>]",
// making it a faithful record of the same value, so rows written BEFORE the explicit field
// existed stay checkable rather than silently unguarded. Mirrors microsoftCreationAccountID
// (accountId + aid=) and googleAdsCreationCustomerID (customerId + ocid=).
//
// An EMPTY return means "unknown, proceed": absence must not become a new failure signal for
// pre-existing rows, so only a present-AND-different id is treated as a mismatch by callers.
func linkedInCreationAccountID(campaign *model.Campaign) string {
	if campaign == nil || len(campaign.Result) == 0 {
		return ""
	}
	var blob struct {
		AccountID   string `json:"accountId"`
		LinkedInURL string `json:"linkedInUrl"`
	}
	if err := json.Unmarshal(campaign.Result, &blob); err != nil {
		return ""
	}
	if id := strings.TrimSpace(blob.AccountID); id != "" {
		return id
	}
	u, err := url.Parse(blob.LinkedInURL)
	if err != nil {
		return ""
	}
	// ".../campaignmanager/accounts/<accountID>/campaigns..." — take the segment that
	// FOLLOWS "accounts". Indexing a fixed position would silently read the wrong segment
	// if the path shape ever changes; requiring the literal marker fails closed to "unknown".
	segs := strings.Split(strings.Trim(u.Path, "/"), "/")
	for i, seg := range segs {
		if seg == "accounts" && i+1 < len(segs) {
			return strings.TrimSpace(segs[i+1])
		}
	}
	return ""
}

// verifyLinkedInAccountMatch refuses an operation on a campaign that was created under a
// DIFFERENT sponsored ad account than the project's current connection resolves to.
//
// LinkedIn campaign ids are unique only WITHIN an ad account, and the project's connection
// can be re-pointed between create and a later read/toggle. Without this check the stored
// PlatformCampaignID is addressed against the NEW account, where it either matches nothing —
// rendered as a campaign with genuinely zero activity on the read path — or collides with an
// unrelated campaign, whose numbers become this campaign's measurement or whose delivery is
// changed by the toggle.
//
// Shared by ReadMetrics and ToggleStatus so the two cannot drift, and returns
// domain.ErrCampaignAccountMismatch exactly as the google-ads and microsoft adapters do.
//
// Takes the account id as a plain string rather than the client the microsoft/reddit/twitter
// siblings accept: those build their client inside a resolve* helper and the caller never holds
// the raw id, so client.AccountID() is their only accessible source. Here — and on meta — the
// call site already has res.accountID in hand, so threading the client through would add a
// dependency for no additional information. This helper owns the trimming so both callers and
// the comparison speak one form.
func verifyLinkedInAccountMatch(op string, campaign *model.Campaign, accountID string) error {
	created := linkedInCreationAccountID(campaign)
	current := strings.TrimSpace(accountID)
	// Neither unknown is a mismatch. An absent CREATED id is the pre-existing-row case. An
	// empty CURRENT id cannot prove anything either — "not selected" is an absence, not a
	// different account, and reporting one would render as "resolves to account " with an
	// empty name. resolveLinkedInCredentials already refuses an account-less connection with
	// ErrAccountNotSelected, so this arm is unreachable today; it is stated rather than relied
	// upon so the guard stays correct if that precondition is ever relaxed, as it is on meta.
	if created == "" || current == "" || created == current {
		return nil
	}
	return fmt.Errorf("%s: campaign %s was created under linkedin ad account %s but the project's current connection resolves to account %s: %w",
		op, campaign.PlatformCampaignID, created, current, domain.ErrCampaignAccountMismatch)
}

// linkedinRunStatus maps the service run state (active/paused) to LinkedIn's status enum.
func linkedinRunStatus(status string) (string, error) {
	switch status {
	case model.CampaignRunActive:
		return linkedin.StatusActive, nil
	case model.CampaignRunPaused:
		return linkedin.StatusPaused, nil
	default:
		return "", fmt.Errorf("unsupported campaign run status %q (want %q or %q)", status, model.CampaignRunActive, model.CampaignRunPaused)
	}
}

// linkedinSnapshotConfig returns the copy of cfg that is persisted to config_snapshot
// (stored UNENCRYPTED and indexed).
//
// Every caller string that the client does not shape-check goes through sanitizeSnapshotText
// — the helper X's tweetText and Microsoft's keywords use — which reduces any link-shaped run
// to scheme+host and drops one carrying userinfo. The fields that matter are
// Variants[].IntroText, Headline, Description and Name: operator-authored ad copy where a link
// gets pasted, and a password-reset or magic-link URL keeps its secret in the PATH as readily as
// in the query.
// GeoTargets[].Label, TargetingProfile and TargetingProfiles[].ID/Label are caller labels and
// selectors bound for the same column and get the same treatment. So are
// TargetingProfiles[].Skills/Groups: validFacets checks them only on the profile
// TargetingProfile SELECTS, so an unselected profile's facets reach the snapshot as typed. An
// ordinary label, id or facet URN has no link-shaped run and passes through unchanged.
//
// Kept verbatim, because the client refuses anything that could carry a URL before a campaign
// (and so a snapshot) exists: Variants[].ImageURN (urn:li:image:<id> only), EmployerExclusions
// (validFacets: facet URNs only, and creation is refused when no profile matches), and
// AdAccountID (refused unless it equals the connection's account). GeoTargets[].URN,
// Variants[].ImageAssetID and Variants[].VideoAssetID (stored asset keys, canonical uuids),
// Variants[].CallToAction (one of
// linkedin.CallToActionLabels), numbers, flags and dates are kept too.
// Bidding is kept verbatim too: resolveBidding refuses a strategy other than automatic or
// manual before anything is sent, and bidAmount is a number
// (TestConfigSnapshot_BiddingRoundTripsThroughTheValidator replays the stored copy).
//
// cfg is passed by value but its slices share backing arrays with the config Dispatch sends,
// so every slice that is rewritten is REALLOCATED first: the FULL text must still reach
// LinkedIn, and only the stored copy is redacted.
func linkedinSnapshotConfig(cfg linkedinConfig) linkedinConfig {
	snapshot := cfg
	snapshot.TargetingProfile = sanitizeSnapshotText(cfg.TargetingProfile)
	if cfg.Variants != nil {
		snapshot.Variants = make([]linkedin.CreativeVariant, len(cfg.Variants))
		copy(snapshot.Variants, cfg.Variants)
		for i := range snapshot.Variants {
			snapshot.Variants[i].IntroText = sanitizeSnapshotText(cfg.Variants[i].IntroText)
			snapshot.Variants[i].Headline = sanitizeSnapshotText(cfg.Variants[i].Headline)
			snapshot.Variants[i].Name = sanitizeSnapshotText(cfg.Variants[i].Name)
			snapshot.Variants[i].Description = sanitizeSnapshotText(cfg.Variants[i].Description)
		}
	}
	if cfg.TextAds != nil {
		snapshot.TextAds = make([]linkedin.TextAd, len(cfg.TextAds))
		copy(snapshot.TextAds, cfg.TextAds)
		for i := range snapshot.TextAds {
			snapshot.TextAds[i].Headline = sanitizeSnapshotText(cfg.TextAds[i].Headline)
			snapshot.TextAds[i].Description = sanitizeSnapshotText(cfg.TextAds[i].Description)
		}
	}
	if cfg.CarouselCards != nil {
		// A card's destination is reduced to scheme and host (sanitizeSnapshotURL): the
		// path and query are caller text that may carry tokens.
		snapshot.CarouselCards = make([]linkedin.CarouselCard, len(cfg.CarouselCards))
		copy(snapshot.CarouselCards, cfg.CarouselCards)
		for i := range snapshot.CarouselCards {
			snapshot.CarouselCards[i].Headline = sanitizeSnapshotText(cfg.CarouselCards[i].Headline)
			snapshot.CarouselCards[i].DestinationURL = sanitizeSnapshotURL(cfg.CarouselCards[i].DestinationURL)
		}
	}
	snapshot.CarouselIntroText = sanitizeSnapshotText(cfg.CarouselIntroText)
	snapshot.DocumentTitle = sanitizeSnapshotText(cfg.DocumentTitle)
	snapshot.DocumentIntroText = sanitizeSnapshotText(cfg.DocumentIntroText)
	if cfg.GeoTargets != nil {
		snapshot.GeoTargets = make([]linkedin.GeoTarget, len(cfg.GeoTargets))
		copy(snapshot.GeoTargets, cfg.GeoTargets)
		for i := range snapshot.GeoTargets {
			snapshot.GeoTargets[i].Label = sanitizeSnapshotText(cfg.GeoTargets[i].Label)
		}
	}
	if cfg.TargetingProfiles != nil {
		snapshot.TargetingProfiles = make([]linkedin.TargetingProfileConfig, len(cfg.TargetingProfiles))
		copy(snapshot.TargetingProfiles, cfg.TargetingProfiles)
		for i := range snapshot.TargetingProfiles {
			snapshot.TargetingProfiles[i].ID = sanitizeSnapshotText(cfg.TargetingProfiles[i].ID)
			snapshot.TargetingProfiles[i].Label = sanitizeSnapshotText(cfg.TargetingProfiles[i].Label)
			snapshot.TargetingProfiles[i].Skills = sanitizeSnapshotTexts(cfg.TargetingProfiles[i].Skills)
			snapshot.TargetingProfiles[i].Groups = sanitizeSnapshotTexts(cfg.TargetingProfiles[i].Groups)
		}
	}
	return snapshot
}

// campaignFromLinkedIn maps the client result to the persistence model: upstream id,
// name, result blob, the budget/schedule/ConfigSnapshot (via applyCampaignConfig), and
// a status derived from what was confirmed created — one of `created`,
// `created_degraded` (creative shortfall), `pending` (a reused campaign the targeting stop
// left for reconciliation, id kept), `group_created` (group only), or `unconfirmed`
// (neither id). requestedVariants is how many creatives the caller asked
// for, used to detect a creative shortfall.
func campaignFromLinkedIn(ctx context.Context, r *linkedin.CampaignResult, requestedVariants int, cfg linkedinConfig) *model.Campaign {
	c := &model.Campaign{
		PlatformCampaignID: r.CampaignID,
		CampaignName:       r.CampaignName,
	}
	// Derive the status from what was actually confirmed created. Start UNCONFIRMED and
	// only claim `created` once a real campaign id exists — a group-*ambiguous* partial
	// returns BOTH CampaignID == "" and CampaignGroupID == "" (client.go buildResult on
	// the group-create failure path), and defaulting to `created` there would stamp
	// "created" on an object where nothing was confirmed.
	switch {
	case r.CampaignID != "":
		c.Status = campaignStatusCreated
		if r.CreativeCount < requestedVariants {
			// The campaign exists but fewer creatives were created than requested — a
			// DEGRADED success (mirrors the reddit/meta/twitter created_degraded handling).
			// NOTE: today the LinkedIn client aborts (returns an error) on the FIRST
			// creative failure, so a clean (result, nil) success normally has
			// CreativeCount == requested; this guard is defensive so a shortfall is never
			// silently reported as a clean `created` (and flags the count on the
			// retained-error path).
			c.Status = campaignStatusCreatedDegraded
		}
		if len(r.ConversionsFailed) > 0 {
			// A conversion rule the caller asked for is not associated (#552): the campaign
			// exists (PAUSED when this run created it; a campaign reused by name keeps its own
			// status) but would not report those conversions. The steps name each id to
			// associate in Campaign Manager.
			c.Status = campaignStatusCreatedDegraded
		}
		if r.TargetingNotApplied || r.BoostCreativeUnverified {
			// The client stopped on a campaign found by name because linkedInConfig.targeting is
			// written only into a campaign this run creates (#552): the requested targeting was
			// neither checked nor applied and no creative exists. created_degraded would be
			// preserved AND reused by the orchestrator, so a repeated request would report success.
			// This is the retained partial orphan instead: 'pending' with the campaign id kept for
			// repair, which isReusableCampaign refuses, so a retry answers "reconciliation
			// required". It is what Microsoft's equivalent stop (a 'created' row returned with an
			// error) is flattened to; stamped here so the row says so without relying on that.
			c.Status = model.CampaignStatusPending
		}
	case r.CampaignGroupID != "":
		// The campaign GROUP was created but the CAMPAIGN failed/left-ambiguous with an
		// EMPTY CampaignID. We must NOT stuff the group id into PlatformCampaignID: the
		// orchestrator's idempotency treats ANY non-empty PlatformCampaignID as "campaign
		// finished upstream" and short-circuits a later dispatch to success — so a
		// group-only orphan would look permanently succeeded and the campaign would never
		// be created on retry. PlatformCampaignID stays EMPTY (no campaign exists) so the
		// idempotency fast path does NOT treat it as complete; the retained claim then
		// blocks a blind re-dispatch (recovery awaits LFXV2-2665). The group orphan is
		// preserved in Result (CampaignGroupID) + the group_created status for reconciliation.
		c.Status = campaignStatusGroupCreated
	default:
		// Neither id present — a group-ambiguous partial where even the group create is
		// unconfirmed. Leave the status unconfirmed rather than falsely `created`; the
		// claim is retained by the caller and Result carries the reconcile blob.
		c.Status = campaignStatusUnconfirmed
	}
	// Persist the budget/schedule/config the caller supplied (LinkedIn honors a
	// lifetime-vs-daily budget flag). ConfigSnapshot captures the validated config with its
	// caller free text redacted — see linkedinSnapshotConfig.
	applyCampaignConfig(ctx, c, cfg.BudgetUSD, cfg.LifetimeBudget, cfg.StartDate, cfg.EndDate, linkedinSnapshotConfig(cfg))
	// Record the create-time employer exclusions in the service-owned result blob (#666): the
	// config snapshot can be replaced by a caller's campaign update, so the targeting update lever
	// reads them from here. Only when THIS run created the campaign (r.CampaignCreated, set on
	// partial results too): a campaign found by name keeps the targeting it had, so this request's
	// list would misstate it. Non-nil when recorded, so "recorded as none" differs from "not
	// recorded", which the lever refuses.
	if r.CampaignCreated {
		exclusions := append([]string{}, cfg.EmployerExclusions...)
		r.EmployerExclusions = &exclusions
		// The permanent-only location choice (#837), for the same lever: an update keeps it.
		if cfg.LocationFacet == linkedin.FacetProfileLocations {
			r.LocationFacet = linkedin.FacetProfileLocations
		}
	}
	if raw, err := json.Marshal(r); err != nil {
		// A marshal failure should be near-impossible for this plain struct, but do NOT
		// swallow it: leaving Result empty would make an orphaned campaign harder to
		// reconcile. Log it (the row is still persisted with its id/status).
		slog.WarnContext(ctx, "failed to marshal linkedin campaign result blob (Result left empty)",
			"campaign_id", c.PlatformCampaignID, "error", err)
	} else {
		c.Result = raw
	}
	return c
}
