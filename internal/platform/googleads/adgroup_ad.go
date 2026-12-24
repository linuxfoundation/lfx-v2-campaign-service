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
	"strings"
	"unicode/utf8"
)

// ---------------------------------------------------------------------------
// Ad group + responsive search ad creation (GA-3): adGroups:mutate ->
// adGroupAds:mutate. This makes the campaign->ad group->ad hierarchy real,
// matching the shape of the reddit and microsoft adapters. Keyword/audience
// targeting on the resulting ad group is GA-4 (see targeting.go) — this file
// calls into it after the ad is created.
// ---------------------------------------------------------------------------

const (
	// adGroupTypeSearchStandard is the only ad group type this client creates
	// today — the standard type for a Search-network ad group.
	adGroupTypeSearchStandard = "SEARCH_STANDARD"

	// maxAdGroupNameRunes mirrors the campaign's limit, not the budget's:
	// AdGroup.name is bounded at 255 CHARACTERS (StringLengthError.TOO_LONG),
	// counted the same way as Campaign.name, not in UTF-8 bytes like
	// CampaignBudget.name. A multibyte ad-group name that fits in 255
	// characters could be rejected by a byte-based check well before the
	// real limit, even though Google would accept it.
	maxAdGroupNameRunes = 255

	// maxFinalURLBytes bounds the ad's composed FinalUrls (the registration URL with the
	// LFX utm_* params appended). Google Ads' v23 System Limits cap a Final URL at 2,084
	// UTF-8 BYTES (not characters — unlike Campaign.name/AdGroup.name, which are measured
	// in runes), including the required protocol prefix; validated on the COMPOSED url up
	// front so a near-limit registration URL can't pass buildAdFinalURL's syntax check and
	// then be rejected only at adGroupAds:mutate — after the budget, campaign, and ad group
	// already exist, orphaning that paid hierarchy for what is purely a local length failure.
	maxFinalURLBytes = 2084

	// minCPCBid/maxCPCBid bound a caller-supplied ad-group CPC bid, expressed in the
	// ad ACCOUNT's currency (not USD — the account's currency is whatever it was
	// opened with, and this client never converts). The range is the same sanity
	// window the Microsoft adapter uses for the same field (microsoft/targeting.go):
	// a floor low enough that no real bid is refused, and a ceiling that catches the
	// units mistake this field invites — a caller passing micros (2_500_000) instead
	// of currency units (2.50) would otherwise set a bid five orders of magnitude
	// over the intent, against a real budget.
	//
	// Neither bound is a Google platform limit. Google's own ceiling is far higher
	// and its floor is currency-dependent, so this is a broker-side guard, and a
	// deliberately loose one: refusing a bid Google would have accepted is the worse
	// failure of the two.
	//
	// The ceiling is sized for the WEAKEST currency an LF account can be opened in,
	// not for USD, precisely because this value is never converted. A 1_000.0 ceiling
	// reads as generous in dollars and refuses ordinary bids in the zero-decimal and
	// low-unit currencies — ~1_000 JPY is under $7, ~2_000 KRW under $2 — so it would
	// have refused creates Google accepts, on accounts this service already supports.
	// 100_000.0 still catches the mistake the guard exists for (micros start at
	// 1_000_000 for a one-unit bid, an order of magnitude above the ceiling in every
	// currency) while clearing any real bid in any of them.
	minCPCBid = 0.01
	maxCPCBid = 100_000.0

	// errCodeDuplicateAdGroupName is Google's AdGroupError code when an ad group
	// name already exists within the campaign — the ad-group analogue of
	// errCodeDuplicateBudgetName/errCodeDuplicateCampaignName. A retry with the
	// same deterministic name (NameSuffix) hits this instead of double-creating.
	errCodeDuplicateAdGroupName = "DUPLICATE_ADGROUP_NAME"
)

// adGroupCreate is the create payload for adGroups:mutate. TargetingSetting is
// set only when the group carries audience segments (GA-4) or observed demographic
// dimensions (#497) (see createAdGroupAndAd) — see
// targetingSetting's doc comment in campaign.go for why this lives at the ad
// group level rather than the campaign level.
//
// CpcBidMicros is omitempty on purpose, and the zero value genuinely means
// "unset" rather than "bid nothing": a manual-CPC ad group created without it
// inherits whatever Google derives for the campaign, which is the behaviour
// every campaign this client created before the field existed had. Emitting an
// explicit 0 instead would be a different request — a zero bid — so the field
// must disappear entirely when the caller supplies no bid.
type adGroupCreate struct {
	Name             string            `json:"name"`
	Campaign         string            `json:"campaign"`
	Status           string            `json:"status"`
	Type             string            `json:"type"`
	CpcBidMicros     int64             `json:"cpcBidMicros,omitempty"`
	TargetingSetting *targetingSetting `json:"targetingSetting,omitempty"`
}

// validateCPCBid validates a caller-supplied ad-group CPC bid and converts it to
// Google's micros.
//
// 0 means UNSET and is returned as (0, nil) — no default is invented. The
// alternative, picking some house default when the caller says nothing, would
// silently change the bid on every campaign created before this field existed.
//
// The omission itself is done by `json:"cpcBidMicros,omitempty"` on adGroupCreate,
// NOT by any flag this function returns: 0 micros reaches the marshaller and the
// field disappears. minCPCBid is what keeps those two meanings from colliding — an
// accepted bid is at least 0.01, so it never rounds to fewer than 10000 micros and
// can never be mistaken for the unset zero. Lowering minCPCBid far enough to break
// that (below 0.0000005) would need an explicit presence flag threaded to the
// payload instead; the Microsoft adapter's validateCpcBid returns exactly such a
// flag because its own payload is not omitempty-driven.
//
// NaN/Inf are rejected before any range comparison, because every comparison
// against NaN is false — a NaN bid would slip past both bounds and then round to
// a garbage int64.
//
// Deliberately NOT built on ValidateBudgetMicros, despite the shared shape (finite
// check, bound, math.Round to micros). That helper's contract is incompatible in the
// one place that matters: it rejects anything rounding to <= 0 micros, so it turns a
// 0 — this function's "caller supplied no bid" — into an error. Routing through it
// would make every create that omits cpcBid fail, which is every caller predating
// this field. The bounds differ too (0.01..1000 in the account currency, versus a
// budget's 1e9 ceiling with no floor). Only microsPerUnit and the
// round-don't-truncate rule are genuinely shared, and both are already single
// definitions.
func validateCPCBid(bid float64) (micros int64, err error) {
	if bid == 0 {
		return 0, nil
	}
	if math.IsNaN(bid) || math.IsInf(bid, 0) {
		return 0, fmt.Errorf("google-ads: cpc bid must be a finite number, got %v", bid)
	}
	if bid < minCPCBid {
		return 0, fmt.Errorf("google-ads: cpc bid must be at least %.2f in the account currency, got %.4f", minCPCBid, bid)
	}
	if bid > maxCPCBid {
		return 0, fmt.Errorf("google-ads: cpc bid %.2f exceeds the maximum %.0f in the account currency", bid, maxCPCBid)
	}
	// math.Round, not truncation, for the same reason the budget conversion rounds:
	// a bid of 0.07 is 0.07000000000000001 in float64, and truncating micros would
	// bill a cent less than the caller asked for on every such value.
	return int64(math.Round(bid * microsPerUnit)), nil
}

// adGroupStatusUpdate is the update payload for adGroups:mutate (status-only toggle,
// mirrors campaignStatusUpdate).
type adGroupStatusUpdate struct {
	ResourceName string `json:"resourceName"`
	Status       string `json:"status"`
}

// responsiveSearchAd is the ad-type payload for an Ad create. Path1/Path2 are the display
// paths (#473), omitted when unset so an ad without them is the payload sent before.
type responsiveSearchAd struct {
	Headlines    []adTextAsset `json:"headlines"`
	Descriptions []adTextAsset `json:"descriptions"`
	Path1        string        `json:"path1,omitempty"`
	Path2        string        `json:"path2,omitempty"`
}

// adCreate is the "ad" object nested in an adGroupAd create.
type adCreate struct {
	FinalUrls          []string            `json:"finalUrls"`
	ResponsiveSearchAd *responsiveSearchAd `json:"responsiveSearchAd,omitempty"`
}

// adGroupAdCreate is the create payload for adGroupAds:mutate.
type adGroupAdCreate struct {
	AdGroup string   `json:"adGroup"`
	Status  string   `json:"status"`
	Ad      adCreate `json:"ad"`
}

// adGroupAdStatusUpdate is the update payload for adGroupAds:mutate (status-only
// toggle, mirrors campaignStatusUpdate).
type adGroupAdStatusUpdate struct {
	ResourceName string `json:"resourceName"`
	Status       string `json:"status"`
}

// isDuplicateAdGroupNameErr reports whether err is Google's AdGroupError
// DUPLICATE_ADGROUP_NAME rejection on a definite 4xx (excluding 429), mirroring
// isDuplicateBudgetNameErr/isDuplicateCampaignNameErr.
func isDuplicateAdGroupNameErr(err error) bool {
	var ae *apiError
	return errors.As(err, &ae) &&
		isDefiniteClientError(ae) &&
		ae.hasErrorCode(errCodeDuplicateAdGroupName)
}

// adGroupAdID splits an adGroupAd resourceName into its ad group id and ad id.
// Unlike most other Google Ads resources, AdGroupAd uses a COMPOSITE trailing
// segment "{adGroupId}~{adId}" (e.g. "customers/1/adGroupAds/111~222") rather
// than a single numeric id — resourceID's plain last-slash split returns that
// whole "111~222" string, so this further splits on "~". Requires EXACTLY two
// components and BOTH must be a non-empty run of ASCII digits (numericID) — a
// third tilde-separated component (e.g. "111~222~333") or a non-numeric half
// is rejected as malformed rather than silently accepted, since the extra/
// non-numeric text would otherwise be carried into res.AdGroupID/AdID and
// later interpolated into a resourceName path by UpdateAdGroupAndAdStatus.
// ALSO validates that the resource KIND is "adGroupAds" (not e.g. "campaigns"),
// so a malformed resource of a wrong type (e.g. "customers/1/campaigns/111~222")
// is correctly rejected rather than incorrectly accepted as a confirmed AdGroupAd.
// Returns ("", "") if the resource name is empty, the resource kind is not
// "adGroupAds", or the trailing segment isn't in that exact shape. AdGroupCriterion
// (GA-4, targeting.go) uses adGroupCriterionID for the same composite shape.
func adGroupAdID(resourceName string) (adGroupID, adID string) {
	// Validate the full resource path structure: customers/<id>/adGroupAds/<composite-id>
	// Split by "/" to validate the resource kind is "adGroupAds" and not something else.
	// Require EXACTLY 4 segments: extra segments indicate a malformed/substituted response.
	pathParts := strings.Split(resourceName, "/")
	if len(pathParts) != 4 || pathParts[0] != "customers" || pathParts[2] != "adGroupAds" {
		return "", ""
	}
	return compositeResourceID(resourceName)
}

// adGroupCriterionID splits an adGroupCriterion resourceName into its ad group id
// and criterion id. Like AdGroupAd, AdGroupCriterion uses a COMPOSITE trailing
// segment "{adGroupId}~{criterionId}" (e.g. "customers/1/adGroupCriteria/111~222")
// rather than a single numeric id. Requires EXACTLY two components and BOTH must be
// a non-empty run of ASCII digits (numericID) — a third tilde-separated component
// or a non-numeric half is rejected as malformed. ALSO validates that the resource
// KIND is "adGroupCriteria" (not e.g. "campaigns" or "adGroupAds") AND that the
// customer segment is THIS client's current account, mirroring
// validateCampaignResource's own cross-account check — a malformed/substituted
// resourceName naming another customer's adGroupCriteria must not be trusted enough
// to persist. Returns ("", "") if the resource name is empty, the resource kind is
// not "adGroupCriteria", the customer segment doesn't match, or the trailing segment
// isn't in the exact composite shape.
func (c *Client) adGroupCriterionID(resourceName string) (adGroupID, criterionID string) {
	// Validate the full resource path structure: customers/<id>/adGroupCriteria/<composite-id>
	// Split by "/" to validate the resource kind is "adGroupCriteria" and not something else.
	// Require EXACTLY 4 segments, matching adGroupAdID: extra segments indicate a
	// malformed/substituted response and must be rejected, not accepted with the
	// extra segments silently ignored.
	pathParts := strings.Split(resourceName, "/")
	if len(pathParts) != 4 || pathParts[0] != "customers" || pathParts[2] != "adGroupCriteria" {
		return "", ""
	}
	if pathParts[1] != c.account.CustomerID {
		return "", ""
	}
	return compositeResourceID(resourceName)
}

// campaignCriterionID is adGroupCriterionID's sibling for campaignCriteria resource names,
// applying the same four checks: exactly four segments, the "campaignCriteria" kind, THIS
// client's customer id, and the composite "{campaignId}~{criterionId}" shape.
//
// It exists because the campaign path previously used bare resourceID, which returns any
// non-empty trailing segment. That accepted a 2xx naming another ACCOUNT's criterion, a
// different resource KIND, another CAMPAIGN's criterion, and even "garbage/4242" — each
// persisted as a successful geo attachment. A resource name is the only proof of what a record
// IS, so a lenient parse here is an identity claim nobody checked.
func (c *Client) campaignCriterionID(resourceName string) (campaignID, criterionID string) {
	pathParts := strings.Split(resourceName, "/")
	if len(pathParts) != 4 || pathParts[0] != "customers" || pathParts[2] != "campaignCriteria" {
		return "", ""
	}
	if pathParts[1] != c.account.CustomerID {
		return "", ""
	}
	return compositeResourceID(resourceName)
}

// compositeResourceID splits a resourceName's trailing "{parentId}~{id}"
// segment — the shape AdGroupAd and AdGroupCriterion resource names use,
// unlike every single-id resource this package otherwise handles via
// resourceID. Returns ("", "") if the resource name is empty or the trailing
// segment isn't in that shape.
func compositeResourceID(resourceName string) (parentID, id string) {
	trailing := resourceID(resourceName)
	if trailing == "" {
		return "", ""
	}
	parts := strings.Split(trailing, "~")
	if len(parts) != 2 || !numericID(parts[0]) || !numericID(parts[1]) {
		return "", ""
	}
	return parts[0], parts[1]
}

// precomputeAdGroupAdInputs validates and derives everything createAdGroupAndAd
// needs (destination URL, ad copy, ad-group name) WITHOUT sending any request.
// CreateCampaign calls this BEFORE the first (budget) mutate: an invalid
// RegistrationURL, an over-length composed final URL, unusable ad copy,
// over-length ad-group name, or bad keyword/audience-segment (GA-4) input
// must fail before any Google Ads resource is created, not after the
// budget+campaign already committed — surfacing it only inside
// createAdGroupAndAd (which runs after both prior mutates) would orphan a
// real campaign+budget with no ad group/ad for what is purely a local
// input-validation failure. medium is the final URL's utm_medium, from
// utmMediumFor(kind).
func precomputeAdGroupAdInputs(in CampaignInput, medium string) (finalURL string, ad adPlan, adGroupName string, keywords []Keyword, audienceSegments []string, err error) {
	finalURL, err = buildAdFinalURL(in.RegistrationURL, in.finalURLTags(medium, utmContentAd))
	if err != nil {
		return "", adPlan{}, "", nil, nil, fmt.Errorf("google-ads ad group/ad creation aborted before any request (invalid destination URL): %w", err)
	}
	if n := len(finalURL); n > maxFinalURLBytes {
		return "", adPlan{}, "", nil, nil, fmt.Errorf("google-ads ad group/ad creation aborted before any request (composed ad final URL is %d bytes, exceeding the %d limit; shorten the registration URL)", n, maxFinalURLBytes)
	}
	ad, err = composeAdCopy(in.Headlines, in.Descriptions, in.EventName, in.Project)
	if err != nil {
		return "", adPlan{}, "", nil, nil, fmt.Errorf("google-ads ad group/ad creation aborted before any request (invalid ad copy): %w", err)
	}
	if err = applyAdPins(&ad, in.HeadlinePins, in.DescriptionPins); err != nil {
		return "", adPlan{}, "", nil, nil, fmt.Errorf("google-ads ad group/ad creation aborted before any request (invalid pins): %w", err)
	}
	if err = applyHeadlineCountdown(&ad, in.countdownHeadline); err != nil {
		return "", adPlan{}, "", nil, nil, fmt.Errorf("google-ads ad group/ad creation aborted before any request (countdown headline): %w", err)
	}
	ad.path1, ad.path2, err = validateSearchAdPaths(in.Path1, in.Path2)
	if err != nil {
		return "", adPlan{}, "", nil, nil, fmt.Errorf("google-ads ad group/ad creation aborted before any request: %w", err)
	}
	adGroupName = ComposeName("Ad Group", in)
	// A convention-named campaign's AdGroups list names each group by its label alone (#766), so this
	// composed single-group name is never sent there and its length must not refuse the campaign.
	if !HasNameBase(in.NameBase) || len(in.AdGroups) == 0 {
		if err := validateEntityName("ad group", adGroupName, utf8.RuneCountInString(adGroupName), maxAdGroupNameRunes, "characters", nameFieldsToShorten(in)); err != nil {
			return "", adPlan{}, "", nil, nil, err
		}
	}
	keywords, err = validateKeywords(in.Keywords)
	if err != nil {
		return "", adPlan{}, "", nil, nil, fmt.Errorf("google-ads ad group/ad creation aborted before any request (invalid keyword input): %w", err)
	}
	audienceSegments, err = validateSearchAudienceSegments(in.AudienceSegments, in.SearchSegments)
	if err != nil {
		return "", adPlan{}, "", nil, nil, fmt.Errorf("google-ads ad group/ad creation aborted before any request (invalid audience segment input): %w", err)
	}
	return finalURL, ad, adGroupName, keywords, audienceSegments, nil
}

// createAdGroupAndAd extends a Search campaign with a PAUSED ad group and its responsive
// search ads: a just-created campaign (CreateCampaign), or a live one (AddSearchAdGroup, #1116).
// The ads are PAUSED on the create and ENABLED inside the paused group when plan.adsEnabled is
// set, which only the live add does. Both are created with a single mutate call each
// (no idempotency key on either), so the same ambiguous/duplicate classification
// used for the budget/campaign applies. Unlike the budget/campaign duplicate
// branches, a DUPLICATE_ADGROUP_NAME on retry does NOT look up the existing ad
// group's id — it is reported the same way the budget/campaign duplicates are,
// "already exists, reconcile by name" — so a retry after an ambiguous or
// duplicate ad-group outcome does not re-attempt the ad create either (there is
// no id to attach it to). That mirrors this package's existing choice to prefer
// simple create-then-catch over find-then-create for named resources; a
// campaign left in that state needs manual reconciliation, same as a
// duplicate-budget or duplicate-campaign orphan today.
//
// finalURL and every field of plan are resolved before the call — on the create by
// preflightCampaignKind (precomputeAdGroupAdInputs, then validateAdGroupPlans) BEFORE
// CreateCampaign's first mutate; on the live add by PlanSearchAdGroupAddition, which applies
// the per-group rules without the campaign-level input or copy padding — so this method
// performs no local validation of its own: by the time it runs, the campaign exists and there
// is nothing left to reject before sending. If plan carries no criteria of any kind (keywords,
// audiences, negative keywords or income/parental exclusions — all optional), the ad
// group/ad are created with no criteria, same as pre-GA-4 behavior.
//
// res is mutated in place (AdGroups/AdGroupName/AdGroupID/AdID/Steps) so the
// caller's existing partial-result plumbing (campaignNamePartial-derived)
// carries whatever was created even when this returns an error.
//
// One plan per ad group: createAdGroupsAndAds loops this over the whole list,
// and a single-group campaign is simply a list of one.
func (c *Client) createAdGroupAndAd(ctx context.Context, campaignResource, campaignID, finalURL string, plan adGroupPlan, res *CampaignResult) error {
	adGroupName := plan.name
	cpcBidMicros := plan.cpcBidMicros
	audienceSegments := plan.audienceSegments

	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("google-ads ad group creation aborted before any request (context already done): %w", ctxErr)
	}

	adGroupCreateVal := adGroupCreate{
		Name:         adGroupName,
		Campaign:     campaignResource,
		Status:       StatusPaused,
		Type:         adGroupTypeSearchStandard,
		CpcBidMicros: cpcBidMicros,
	}
	// See targetingSetting's doc comment (campaign.go): GA-4's audience criteria
	// are AdGroupCriterions, so the observation-only setting must be declared
	// here, on the ad group create, not on the campaign create.
	//
	// The observed demographic dimensions (#497) are declared on the same setting, each
	// bidOnly true, after AUDIENCE. With neither, no targetingSetting is sent, as before.
	// This is a PARTIAL list, unlike Display's displayAudienceTargetingSetting, which
	// restates all four demographic defaults: PARENTAL_STATUS is not a dimension a Search
	// ad group takes a criterion in, so restating it is not obviously safe there, and
	// whether Google merges or replaces a partial list on a Search ad group is one of the
	// questions the #497 validateOnly probe still has to settle.
	var restrictions []targetRestriction
	if len(audienceSegments) > 0 {
		restrictions = append(restrictions, targetRestriction{TargetingDimension: "AUDIENCE", BidOnly: true})
	}
	restrictions = append(restrictions, plan.observed.restrictions()...)
	if len(restrictions) > 0 {
		adGroupCreateVal.TargetingSetting = &targetingSetting{TargetRestrictions: restrictions}
	}
	adGroupReq := mutateRequest{Operations: []mutateOperation{{Create: adGroupCreateVal}}}
	// Record the ad group name before sending the mutate, so that on failure
	// (duplicate, ambiguous) the partial result still carries the deterministic name for
	// reconciliation. With several groups this is also what says HOW FAR the cascade got:
	// the entry exists for every group that was attempted, with an empty ID for the one
	// that failed and no entry at all for the groups never reached.
	isFirstAdGroup := len(res.AdGroups) == 0
	res.AdGroups = append(res.AdGroups, AdGroupResult{Name: adGroupName})
	group := &res.AdGroups[len(res.AdGroups)-1]
	// The scalar AdGroupName/AdGroupID/AdID predate multi-group support and are kept
	// populated from the FIRST group, so every existing reader — the dispatcher's
	// status toggle, the campaign_settings readback, persisted result blobs — keeps
	// working unchanged on a single-group campaign and still resolves to a real ad
	// group on a multi-group one.
	if isFirstAdGroup {
		res.AdGroupName = adGroupName
	}
	adGroupResp, err := c.doRequest(ctx, http.MethodPost, c.customerPath("adGroups:mutate"), adGroupReq, false)
	if err != nil {
		switch {
		case isDuplicateAdGroupNameErr(err):
			return fmt.Errorf("google-ads ad group %q already exists (DUPLICATE_ADGROUP_NAME) — a prior attempt likely created it; verify in Google Ads before retrying: %w", adGroupName, err)
		case createOutcomeAmbiguous(err):
			return fmt.Errorf("google-ads ad group creation UNCONFIRMED (%q may exist — verify in Google Ads before retrying): %w", adGroupName, err)
		default:
			return fmt.Errorf("google-ads ad group creation failed (campaign %s created): %w", campaignID, err)
		}
	}
	adGroupResource, adGroupID, err := firstResourceName(adGroupResp)
	if err != nil {
		return fmt.Errorf("google-ads ad group creation UNCONFIRMED (%q may exist — verify in Google Ads before retrying): %w", adGroupName, err)
	}
	// firstResourceName only extracts a trailing id; it does not check resource kind or
	// account. Without this, a malformed/wrong-account 2xx (e.g. a different customer's
	// adGroups resource) would be accepted as confirmed and its id persisted as AdGroupID.
	if verr := c.validateResourceKind("adGroups", adGroupResource, true); verr != nil {
		return fmt.Errorf("google-ads ad group creation UNCONFIRMED (%q may exist — verify in Google Ads before retrying): %w", adGroupName, verr)
	}
	group.ID = adGroupID
	if isFirstAdGroup {
		res.AdGroupID = adGroupID
	}
	// Two variants rather than one with a formatted zero: the step log is read by
	// operators reconciling a campaign against the account, and "CpcBidMicros 0" would
	// read as a zero bid that was set rather than a field that was never sent. Neither
	// variant claims what the presence or absence of a bid does to serving — that is
	// Google's behaviour to state, not this client's, and it has not been verified
	// against a live account from here.
	if cpcBidMicros > 0 {
		res.Steps = append(res.Steps, fmt.Sprintf("Ad group created: %s (PAUSED, %s, CPC bid %.2f in the account currency)",
			adGroupID, adGroupTypeSearchStandard, float64(cpcBidMicros)/microsPerUnit))
	} else {
		res.Steps = append(res.Steps, fmt.Sprintf("Ad group created: %s (PAUSED, %s, no CPC bid set)", adGroupID, adGroupTypeSearchStandard))
	}

	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("google-ads ad creation aborted after ad group %s created (context done before ad create; the ad group has no ad yet): %w", adGroupID, ctxErr)
	}

	// Every ad in the group goes in ONE mutate. Google applies a mutate atomically
	// unless partial failure is asked for, so a group either gets all its ads or
	// none — which is the outcome worth having, because a group holding one of the
	// three ads a caller asked for reads as complete in the UI and quietly rotates
	// less copy than the campaign was built to test.
	adStatus := plan.adStatus()
	adOps := make([]mutateOperation, 0, len(plan.ads))
	for _, ad := range plan.ads {
		adOps = append(adOps, mutateOperation{Create: adGroupAdCreate{
			AdGroup: adGroupResource,
			Status:  adStatus,
			Ad: adCreate{
				FinalUrls: []string{finalURL},
				ResponsiveSearchAd: &responsiveSearchAd{
					Headlines:    pinnedTextAssets(ad.headlines, ad.headlinePins),
					Descriptions: pinnedTextAssets(ad.descriptions, ad.descriptionPins),
					Path1:        ad.path1,
					Path2:        ad.path2,
				},
			},
		}})
	}
	adResp, err := c.doRequest(ctx, http.MethodPost, c.customerPath("adGroupAds:mutate"), mutateRequest{Operations: adOps}, false)
	if err != nil {
		if createOutcomeAmbiguous(err) {
			return fmt.Errorf("google-ads ad creation UNCONFIRMED (ad group %s created; %d ad(s) may exist — verify in Google Ads before retrying): %w", adGroupID, len(adOps), err)
		}
		// Ads carry no unique name/duplicate-error code (Google allows duplicate ad
		// content within an ad group), so a definite 4xx here is a straightforward
		// rejection, not a possible prior-attempt collision.
		return fmt.Errorf("google-ads ad creation failed (ad group %s created): %w", adGroupID, err)
	}
	var adResults mutateResponse
	if uErr := json.Unmarshal(adResp, &adResults); uErr != nil || len(adResults.Results) != len(adOps) {
		return fmt.Errorf("google-ads ad creation UNCONFIRMED (ad group %s created; 2xx with a malformed/short mutate response for %d ad(s) — ads may exist — verify in Google Ads before retrying)", adGroupID, len(adOps))
	}
	adIDs := make([]string, 0, len(adOps))
	seen := newResultIDSet(len(adResults.Results))
	for i, r := range adResults.Results {
		adResource := r.ResourceName
		// adGroupAdID validates the resource KIND but not the account; without this, a
		// wrong-account adGroupAds resource would still pass adGroupAdID and could be
		// accepted as this ad. requireNumericID=false: the trailing segment is the
		// composite "{adGroupId}~{adId}" shape, validated by adGroupAdID below.
		if verr := c.validateResourceKind("adGroupAds", adResource, false); verr != nil {
			return fmt.Errorf("google-ads ad creation UNCONFIRMED (ad group %s created; ad %d of %d: %w — verify in Google Ads before retrying)", adGroupID, i+1, len(adOps), verr)
		}
		returnedAdGroupID, adID := adGroupAdID(adResource)
		if adID == "" || returnedAdGroupID == "" {
			return fmt.Errorf("google-ads ad creation UNCONFIRMED (ad group %s created; malformed adGroupAd resource name %q at index %d — verify in Google Ads before retrying)", adGroupID, adResource, i)
		}
		// The adGroupAd resourceName's ad-group-id half must match the ad group this
		// ad was created under — a mismatch means the response doesn't describe the
		// ad this call just created (a malformed/substituted resourceName), so the
		// returned adID cannot be trusted enough to persist.
		if returnedAdGroupID != adGroupID {
			return fmt.Errorf("google-ads ad creation UNCONFIRMED (ad group %s created; adGroupAd resource name %q reports a different ad group id %q — verify in Google Ads before retrying)", adGroupID, adResource, returnedAdGroupID)
		}
		if dup := seen.repeat(adID, i); dup != "" {
			return fmt.Errorf("google-ads ad creation UNCONFIRMED (ad group %s created; %s — "+
				"verify in Google Ads before retrying)", adGroupID, dup)
		}
		adIDs = append(adIDs, adID)
	}
	group.AdIDs = adIDs
	// The scalar AdID is the FIRST ad of the FIRST group, for the same
	// compatibility reason AdGroupID is.
	if isFirstAdGroup && len(adIDs) > 0 {
		res.AdID = adIDs[0]
	}
	if len(adIDs) == 1 {
		res.Steps = append(res.Steps, fmt.Sprintf("Responsive search ad created: %s (%s, %d headlines, %d descriptions)", adIDs[0], adStatus, len(plan.ads[0].headlines), len(plan.ads[0].descriptions)))
	} else {
		res.Steps = append(res.Steps, fmt.Sprintf("Responsive search ads created: %s (%s, %d ads in ad group %s)", strings.Join(adIDs, ", "), adStatus, len(adIDs), adGroupID))
	}
	// The display path each ad carries (#473), so the visible URL an operator set is on the
	// record beside the ad it went to.
	for i, ad := range plan.ads {
		path := searchAdPathStep(ad)
		switch {
		case path == "":
		case len(plan.ads) == 1:
			res.Steps = append(res.Steps, "Ad display path: "+path)
		default:
			res.Steps = append(res.Steps, fmt.Sprintf("Ad %d display path: %s", i+1, path))
		}
	}
	// What composeAdCopy changed in the operator's copy (#441), so a line they never wrote,
	// or one they wrote that was dropped, is visible beside the ad it landed in.
	for i, ad := range plan.ads {
		for _, note := range ad.copyNotes {
			if len(plan.ads) == 1 {
				res.Steps = append(res.Steps, "Ad copy: "+note)
			} else {
				res.Steps = append(res.Steps, fmt.Sprintf("Ad %d copy: %s", i+1, note))
			}
		}
	}

	criteria := plan.criteria()
	if criteria.count() == 0 {
		return nil
	}
	ids, err := c.createAdGroupTargeting(ctx, adGroupResource, adGroupID, criteria)
	if err != nil {
		return err
	}
	group.KeywordCriteriaIDs = ids.keywords
	group.AudienceCriteriaIDs = ids.audiences
	group.NegativeKeywordCriteriaIDs = ids.negativeKeywords
	group.DemographicCriteriaIDs = ids.demographics
	group.ObservedDemographicCriteriaIDs = ids.observed
	if isFirstAdGroup {
		res.KeywordCriteriaIDs = ids.keywords
		res.AudienceCriteriaIDs = ids.audiences
		res.AdGroupDemographicCriteriaIDs = ids.demographics
		res.AdGroupObservedDemographicCriteriaIDs = ids.observed
	}
	res.Steps = append(res.Steps, adGroupCriteriaStep(ids))
	return nil
}

// createAdGroupsAndAds runs the ad group + ad cascade once per planned group.
//
// It stops at the FIRST failure rather than carrying on with the remaining
// groups. A failure here is almost never specific to one group — a dead context,
// a revoked token, a rate limit — and pressing on would turn one reconcilable
// partial into several. What was built is already in res.AdGroups, so the caller
// knows exactly which groups exist and which were never attempted.
func (c *Client) createAdGroupsAndAds(ctx context.Context, campaignResource, campaignID, finalURL string, plans []adGroupPlan, res *CampaignResult) error {
	for i, plan := range plans {
		if err := c.createAdGroupAndAd(ctx, campaignResource, campaignID, finalURL, plan, res); err != nil {
			if len(plans) == 1 {
				return err
			}
			return fmt.Errorf("ad group %d of %d (%d created before it): %w", i+1, len(plans), i, err)
		}
	}
	return nil
}

// AdGroupStatusTarget names one ad group and the ads beneath it for a status
// toggle. One target per ad group, with that group's OWN ads — the ad ids are
// nested rather than flat because an adGroupAd resource name is the composite
// "{adGroupId}~{adId}", so an ad only addresses correctly alongside the group it
// actually belongs to. A flat ad list paired with a single group id is exactly how
// a multi-group campaign ends up toggling group 1's ads over and over.
type AdGroupStatusTarget struct {
	AdGroupID string
	AdIDs     []string
	// NoAds marks a group toggled WITHOUT any of its ads: a campaign resume whose every ad of this
	// group is held as deliberately paused (#1021) enables the group and leaves its ads PAUSED.
	// AdIDs must then be empty; otherwise it must not be.
	NoAds bool
	// AdsOnly marks a group whose ads are toggled WITHOUT the group itself: a campaign resume
	// leaves an ad group held as deliberately paused (#1111) PAUSED but enables its ads beneath
	// it, so they serve once the group is resumed. AdIDs must then be non-empty.
	AdsOnly bool
}

// UpdateAdGroupAndAdStatus toggles ONE ad group and ONE ad, and is a thin wrapper
// over UpdateAdGroupsAndAdsStatus. Kept because a single-group campaign is still the
// common case and reads better at the call site; it carries no logic of its own, so
// the two can never drift.
func (c *Client) UpdateAdGroupAndAdStatus(ctx context.Context, adGroupID, adID, status string) error {
	return c.UpdateAdGroupsAndAdsStatus(ctx, []AdGroupStatusTarget{{AdGroupID: adGroupID, AdIDs: []string{adID}}}, status)
}

// UpdateAdGroupsAndAdsStatus toggles EVERY supplied ad group, and every ad beneath
// each of them, between ENABLED and PAUSED — mirroring UpdateCampaignStatus.
//
// All the ad groups go in ONE adGroups:mutate and all the ads in ONE
// adGroupAds:mutate, in that order. Two calls regardless of how many groups a
// campaign has, which keeps the failure surface the same shape as the original
// single-pair cascade: a failure of the first mutate changed NOTHING, and a failure
// of the second after the first succeeded is a partial cascade. Per-group calls
// would instead produce a staircase of partial states with no single error able to
// describe it.
//
// Both mutates are sent as idempotent (bounded 429 retries are safe: re-applying the
// same status converges, same reasoning as UpdateCampaignStatus). It returns after
// the FIRST failure without attempting the second mutate — the caller
// (GoogleAdsDispatcher.ToggleStatus, which wires this cascade) orders
// campaign/ad-group/ad calls per the children-first-on-ACTIVATE /
// campaign-first-on-PAUSE contract, so a failed ad group update must not mask itself
// as "ad groups ok, ads unknown".
func (c *Client) UpdateAdGroupsAndAdsStatus(ctx context.Context, targets []AdGroupStatusTarget, status string) error {
	if err := c.validateAccountIDs(); err != nil {
		return err
	}
	if status != StatusEnabled && status != StatusPaused {
		return fmt.Errorf("google-ads: unsupported ad group/ad status %q (want %s or %s)", status, StatusEnabled, StatusPaused)
	}
	if len(targets) == 0 {
		return fmt.Errorf("google-ads: cannot update ad group/ad status: no ad groups supplied")
	}

	// Deduplicated rather than refused. Google rejects a mutate carrying two
	// operations against the same resource, and a caller reading ids out of a stored
	// result blob can legitimately see the first ad group twice — the scalar
	// AdGroupID/AdID pair is a COPY of the first entry in AdGroups, so any fallback
	// that merges the two sources repeats it. Refusing would fail a toggle that is
	// perfectly well specified; collapsing the duplicate applies exactly the status
	// the caller asked for.
	seenGroups := make(map[string]bool, len(targets))
	seenAds := make(map[string]bool)
	groupOps := make([]mutateOperation, 0, len(targets))
	adOps := make([]mutateOperation, 0, len(targets))
	// The resource names sent, kept so the response can be checked against WHICH
	// resources Google reports rather than against how many — see
	// checkStatusMutateResults.
	wantGroups := make([]string, 0, len(targets))
	wantAds := make([]string, 0, len(targets))
	for i, t := range targets {
		adGroupID := strings.TrimSpace(t.AdGroupID)
		if adGroupID == "" {
			return fmt.Errorf("google-ads: cannot update ad group/ad status: ad group id must be set (target %d of %d)", i+1, len(targets))
		}
		if !numericID(adGroupID) {
			return fmt.Errorf("google-ads: ad group id %q is not numeric", adGroupID)
		}
		if t.NoAds != (len(t.AdIDs) == 0) {
			if t.NoAds {
				return fmt.Errorf("google-ads: cannot update ad group/ad status: ad group %s is marked NoAds but names ad ids", adGroupID)
			}
			return fmt.Errorf("google-ads: cannot update ad group/ad status: ad group %s has no ad ids", adGroupID)
		}
		if t.AdsOnly && t.NoAds {
			return fmt.Errorf("google-ads: cannot update ad group/ad status: ad group %s is marked both AdsOnly and NoAds", adGroupID)
		}
		if !t.AdsOnly && !seenGroups[adGroupID] {
			seenGroups[adGroupID] = true
			groupName := "customers/" + c.account.CustomerID + "/adGroups/" + adGroupID
			wantGroups = append(wantGroups, groupName)
			groupOps = append(groupOps, mutateOperation{
				Update: adGroupStatusUpdate{
					ResourceName: groupName,
					Status:       status,
				},
				UpdateMask: "status",
			})
		}
		for _, adID := range t.AdIDs {
			adID = strings.TrimSpace(adID)
			if adID == "" {
				return fmt.Errorf("google-ads: cannot update ad group/ad status: ad group %s has an empty ad id", adGroupID)
			}
			if !numericID(adID) {
				return fmt.Errorf("google-ads: ad id %q is not numeric", adID)
			}
			// Keyed on the COMPOSITE: the same ad id under two different ad groups is
			// two different adGroupAd resources, and only the pair identifies one.
			composite := adGroupID + "~" + adID
			if seenAds[composite] {
				continue
			}
			seenAds[composite] = true
			adName := "customers/" + c.account.CustomerID + "/adGroupAds/" + composite
			wantAds = append(wantAds, adName)
			adOps = append(adOps, mutateOperation{
				Update: adGroupAdStatusUpdate{
					ResourceName: adName,
					Status:       status,
				},
				UpdateMask: "status",
			})
		}
	}

	// Every group was AdsOnly (each held as deliberately paused, #1111): no ad group to send.
	if len(groupOps) == 0 {
		return c.updateAdsStatusOnly(ctx, adOps, wantAds)
	}
	groupResp, retries, err := c.doRequestCounted(ctx, http.MethodPost, c.customerPath("adGroups:mutate"), mutateRequest{Operations: groupOps}, true)
	if err != nil {
		return retriedUnconfirmed("ad group status update", retries,
			fmt.Errorf("google-ads ad group status update to %s failed (%d ad group(s)): %w", status, len(groupOps), err))
	}
	// Result count checked for the same reason the create path checks it, and the
	// reason is NEW here: one operation per ad group means a short response is a 2xx
	// that covers only some of them, and reporting the whole toggle applied would be
	// a lie about every group past the last result. Unconfirmed, not failed — the
	// operations it does cover did apply.
	// Wrapped as a partial cascade so IsOutcomeUnconfirmed sees it: a short response
	// means SOME ad groups flipped, which is precisely "may be applied — verify
	// before retrying" rather than "nothing changed".
	if err := c.checkStatusMutateResults(groupResp, "adGroups", "ad group", wantGroups, true); err != nil {
		return &partialCascadeError{stage: "ad group", err: err}
	}

	// Every group was NoAds (each of its ads held as deliberately paused, #1021): no ad to send.
	if len(adOps) == 0 {
		return nil
	}

	// Deliberately NOT routed through doRequestCounted (#347), though it is an idempotent
	// mutate like the five that are. Every failure here is already wrapped in
	// partialCascadeError, which reports Unconfirmed(), so a retried-then-definitely-refused
	// attempt is ALREADY ambiguous and retriedUnconfirmed would be a guaranteed no-op — its
	// third clause drops anything IsOutcomeUnconfirmed already holds. The ad group stage above
	// needs the wrap because its failure arm returns a plain error: nothing preceded it in this
	// function, so there is no partial cascade to assert.
	adResp, err := c.doRequest(ctx, http.MethodPost, c.customerPath("adGroupAds:mutate"), mutateRequest{Operations: adOps}, true)
	if err != nil {
		// The ad group update already succeeded, and the ad update failed.
		// This is a partial cascade: the tree is partially applied. Wrap the error
		// so IsOutcomeUnconfirmed recognizes it as unconfirmed, matching the pattern
		// used by the reddit and twitter cascade clients.
		return &partialCascadeError{stage: "ad", err: err}
	}
	if err := c.checkStatusMutateResults(adResp, "adGroupAds", "ad", wantAds, false); err != nil {
		// Same reasoning: the ad groups are already flipped, so a short ad response
		// leaves a partially-applied tree.
		return &partialCascadeError{stage: "ad", err: err}
	}
	return nil
}

// updateAdsStatusOnly sends the ads stage of UpdateAdGroupsAndAdsStatus when no ad group is
// toggled (#1111). Nothing preceded it, so a definite failure changed nothing and is returned as
// the ad group stage's is; an acknowledgement that does not name every ad is unconfirmed.
func (c *Client) updateAdsStatusOnly(ctx context.Context, adOps []mutateOperation, wantAds []string) error {
	adResp, retries, err := c.doRequestCounted(ctx, http.MethodPost, c.customerPath("adGroupAds:mutate"), mutateRequest{Operations: adOps}, true)
	if err != nil {
		return retriedUnconfirmed("ad status update", retries,
			fmt.Errorf("google-ads ad status update failed (%d ad(s)): %w", len(adOps), err))
	}
	if err := c.checkStatusMutateResults(adResp, "adGroupAds", "ad", wantAds, false); err != nil {
		return &partialCascadeError{stage: "ad", err: err}
	}
	return nil
}

// checkStatusMutateResults reports a 2xx that does not account for every operation
// as UNCONFIRMED.
//
// Matched by RESOURCE NAME, as a set, not by count. A count alone answers "did
// Google send back as many results as I sent operations", which is the wrong
// question when the operations address different resources: three results for three
// operations satisfies it even when all three name the same ad group and two of the
// three the caller asked about were never touched. The set answers the question that
// matters — is every resource I asked about accounted for.
//
// Deliberately set-based rather than positional. Google documents results as
// corresponding to the operations sent, but this client has no need of that
// guarantee, and a positional check would turn any future reordering into a failed
// toggle of work that actually applied.
//
// It still accepts MORE results than operations without complaint, for the reason
// this tolerance was introduced: extra results are Google reporting extra work, and
// are not evidence that the work this client asked for went undone. Failing a
// correct toggle over them is the over-refusal this guard must not commit — which
// is also why a name that fails validateResourceKind only fails to SATISFY an
// expectation rather than failing the check outright. An unrecognized extra name is
// ignored exactly like any other extra result; only a name this client sent and did
// not get back is a problem.
func (c *Client) checkStatusMutateResults(resp []byte, resourceKind, kind string, want []string, requireNumericID bool) error {
	unconfirmed := func(detail string) error {
		return fmt.Errorf("google-ads %s status update UNCONFIRMED (2xx but %s — verify in Google Ads before retrying)", kind, detail)
	}

	var mr mutateResponse
	if err := json.Unmarshal(resp, &mr); err != nil {
		return unconfirmed("the mutate response could not be parsed")
	}

	got := make(map[string]bool, len(mr.Results))
	for _, r := range mr.Results {
		// Checked for kind and account before it can account for anything: a name
		// from another account, or naming another resource type, is not evidence
		// that the operation this client sent was applied.
		if err := c.validateResourceKind(resourceKind, r.ResourceName, requireNumericID); err != nil {
			continue
		}
		got[r.ResourceName] = true
	}

	missing := make([]string, 0, len(want))
	for _, name := range want {
		if !got[name] {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		return unconfirmed(fmt.Sprintf("%d of %d %s(s) are unaccounted for in the %d result(s) returned, starting with %q",
			len(missing), len(want), kind, len(mr.Results), missing[0]))
	}
	return nil
}

// partialCascadeError marks a status cascade that applied upstream and then came
// up short at the named stage: the run state is PARTIALLY applied. Its Unconfirmed()
// reports true so the caller (via IsOutcomeUnconfirmed) treats it as "may be
// applied — verify before retrying" rather than "not modified"; a retry re-runs
// the idempotent cascade.
//
// stage is "ad" for the classic case (the ad groups flipped, the ads did not) and
// "ad group" for a multi-group toggle whose own adGroups:mutate covered only some of
// the groups it was given — equally partial, one stage earlier.
type partialCascadeError struct {
	stage string
	err   error
}

func (e *partialCascadeError) Error() string {
	return "google-ads: status cascade partially applied — the " + e.stage + " stage failed after the preceding ones succeeded: " + e.err.Error()
}

func (e *partialCascadeError) Unwrap() error { return e.err }

// Unconfirmed marks the outcome as ambiguous-applied for IsOutcomeUnconfirmed.
func (e *partialCascadeError) Unconfirmed() bool { return true }

// numericID reports whether s is a non-empty run of ASCII digits — the same
// shape check UpdateCampaignStatus applies to a campaign id, reused here so an
// id interpolated into a resourceName can't alter the resource path.
// strconv.ParseUint accepts a leading "+", so explicitly reject every rune outside 0–9.
func numericID(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
