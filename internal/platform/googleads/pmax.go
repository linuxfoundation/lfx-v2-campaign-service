// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"fmt"
	"net/http"
)

const (
	// advertisingChannelPerformanceMax is the channel type for Performance Max —
	// one campaign serving Search, Display, YouTube, Discover, Gmail and Maps from a
	// single asset group, as opposed to SEARCH or DEMAND_GEN.
	advertisingChannelPerformanceMax = "PERFORMANCE_MAX"

	// assetAutomationFinalURLExpansion is the AssetAutomationType that carries final-URL
	// expansion at v23 (still a member of AssetAutomationTypeEnum at v26), and assetAutomationOptedOut the status that turns it off. v23
	// removed `url_expansion_opt_out` from the campaign and the asset group alike, but it
	// did NOT remove the control: it moved into `campaign.asset_automation_settings`,
	// which is settable at CREATE and supported on this channel.
	//
	// VERIFIED against the live API (2026-10-19), validateOnly so nothing was created:
	// `googleAdsFields:search` for `%asset_automation%` returns
	// `campaign.asset_automation_settings` (google.ads.googleads.v23.resources.
	// Campaign.AssetAutomationSetting), and a `campaigns:mutate` of the probe-D payload
	// plus the setting below validated 200. A deliberately bogus type on the same payload
	// is rejected naming `AssetAutomationTypeEnum.AssetAutomationType`, so the value below
	// is a real member of that enum and not a string Google ignored.
	assetAutomationFinalURLExpansion = "FINAL_URL_EXPANSION_TEXT_ASSET_AUTOMATION"
	assetAutomationOptedOut          = "OPTED_OUT"
	// assetAutomationOptedIn is the status a caller's PerformanceMaxFinalURLExpansion sends
	// instead (#830): the other member of AssetAutomationStatusEnum. Not probed yet.
	assetAutomationOptedIn = "OPTED_IN"

	// expansionOptedOutStep records, for a campaign THIS request created, that the opt-out
	// went out with the create. It is a plain step and not an ACTION REQUIRED: the setting
	// is in the payload below, so there is nothing for an operator to do. It stays in
	// `Steps` because the operator reading them is often looking at a partial failure and
	// finishing the work by hand, and "expansion is already off" is the thing they would
	// otherwise go and check.
	expansionOptedOutStep = "Final-URL expansion: OPTED OUT at create (campaign.asset_automation_settings), so expanded URLs cannot strip the UTM attribution the data pipeline parses back out"

	// expansionActionRequiredIfExists is for the three arms that cannot confirm the
	// campaign: a duplicate BUDGET name (the budget name is this client's idempotency key,
	// so a re-dispatch fails there before campaigns:mutate is attempted, and the attempt
	// that created that budget may have got past Step 2), DUPLICATE_CAMPAIGN_NAME (a prior
	// attempt created it, and that attempt may well have died before printing this step)
	// and an ambiguous outcome.
	//
	// It survives the opt-out above, and the reason is the whole point of the hedge: the
	// campaign these arms are talking about was created by SOME EARLIER ATTEMPT, which may
	// predate this service ever sending the setting. All three already send the operator
	// to the Google Ads UI to check; if what is there was created without the opt-out,
	// expansion is on and nothing else will say so.
	//
	// The 2026-10-16 prod dispatches are NOT examples of that campaign, and this doc used
	// to cite them as if they were. Both died at `campaigns:mutate` with HTTP 400 — probe
	// A below is that same payload rejected outright as INVALID_ARGUMENT on the removed
	// `urlExpansionOptOut` field — so neither left a campaign for an operator to find.
	// What they left is an orphan BUDGET, which is the duplicate-budget arm's subject and
	// a different thing. The attempt this hedge is about is a hypothetical older one, not
	// a recorded one; keeping a real incident attached to it made the premise read as
	// established when it is precautionary.
	expansionActionRequiredIfExists = "ACTION REQUIRED: if that campaign exists, check its final-URL expansion in the Google Ads UI and turn it OFF if it is on — this service now opts out at create, but a campaign left by an earlier attempt may predate that, and expanded URLs carry none of the UTM attribution the data pipeline parses back out"
)

// expansionOptedInStep records that the create opted IN to final-URL expansion because the
// caller asked for it (PerformanceMaxFinalURLExpansion, #830). It names the cost the opt-out
// exists to avoid, so the operator who turned it on reads it beside the campaign.
const expansionOptedInStep = "Final-URL expansion: OPTED IN at create, as requested (campaign.asset_automation_settings) — Google may send traffic to other pages of the site, whose URLs need not carry the UTM attribution the data pipeline parses back out"

// performanceMaxExpansion is the final-URL expansion status a Performance Max create sends,
// the step that records it, and the hedge for a campaign an earlier attempt may have left
// (#830). Opted out, the default, is what every create sent before #830. Opted in there is
// no hedge: it tells the operator to turn expansion OFF, the opposite of what was asked.
func performanceMaxExpansion(optIn bool) (status, step, hedge string) {
	if optIn {
		return assetAutomationOptedIn, expansionOptedInStep, ""
	}
	return assetAutomationOptedOut, expansionOptedOutStep, expansionActionRequiredIfExists
}

// appendNonEmpty appends s to steps unless it is empty.
func appendNonEmpty(steps []string, s string) []string {
	if s == "" {
		return steps
	}
	return append(steps, s)
}

// assetAutomationSetting is one entry of `campaign.asset_automation_settings`. Both
// fields are sent unconditionally — no `omitempty` — for the reason
// BrandGuidelinesEnabled states: an omitted field leaves the outcome to Google's own
// default rather than to this service, and the default here is the behaviour the opt-out
// exists to prevent.
type assetAutomationSetting struct {
	AssetAutomationType   string `json:"assetAutomationType"`
	AssetAutomationStatus string `json:"assetAutomationStatus"`
}

// performanceMaxCampaignCreate is a THIRD payload shape rather than a widened
// campaignCreate, for the reason demandGenCampaignCreate states: the channels disagree
// on required fields. Performance Max rejects `networkSettings` (it has no network to
// choose — it serves on all of them by definition) and rejects `manualCpc`, and it is
// the only one of the five channel payloads that carries `brandGuidelinesEnabled`.
type performanceMaxCampaignCreate struct {
	Name                           string `json:"name"`
	Status                         string `json:"status"`
	AdvertisingChannelType         string `json:"advertisingChannelType"`
	CampaignBudget                 string `json:"campaignBudget"`
	ContainsEuPoliticalAdvertising string `json:"containsEuPoliticalAdvertising"`
	// biddingFields is embedded ANONYMOUSLY, as on both other channel payloads, so the
	// oneof invariant keeps one definition. What is channel-specific is which
	// strategies may be sent, and that lives in validateBiddingPlan — here, the four
	// conversion-based strategies, because Performance Max has no manual bidding and
	// no maximize-clicks.
	biddingFields
	// trackingFields is embedded ANONYMOUSLY, like biddingFields: the caller's tracking
	// template, final URL suffix and custom parameters (G34), all omitempty.
	trackingFields
	// Performance Max attaches its location criteria at the CAMPAIGN level, like
	// Search and unlike Demand Gen — so this setting governs criteria this campaign
	// actually carries, and without it a "US" target serves to anyone worldwide
	// showing interest in the US. See the type's doc in campaign.go.
	GeoTargetTypeSetting geoTargetTypeSetting `json:"geoTargetTypeSetting"`
	// BrandGuidelinesEnabled is sent EXPLICITLY as false, and no `omitempty` guards it:
	// the whole point is that `false` reaches Google, and an omitted field would take the
	// account's own setting instead.
	//
	// VERIFIED against the live API (2026-10-16), the way demandgen.go records its own
	// validateOnly result. A prod dispatch on 2026-10-16 created the budget and then lost
	// the campaign to HTTP 400, twice; the probes below ran the same day, against the real
	// account, all of them validateOnly so nothing was created. Same payload each time bar
	// one field. A, B and D are the probe scripts' own labels, kept so this comment and
	// the full table in docs/knowledge/log/2026-10-19-LFXV2-2665-pmax-v23-create.md name
	// the same probes; these three are the ones the conclusion rests on, and the gap where
	// C would be is that label never having been used, not a probe omitted here.
	//
	//   A. the prod payload as sent          → 400 INVALID_ARGUMENT, Unknown name
	//                                          "urlExpansionOptOut" at 'operations[0].create'
	//   B. A minus urlExpansionOptOut        → 400 REQUIRED_BUSINESS_NAME_ASSET_NOT_LINKED
	//                                          + REQUIRED_LOGO_ASSET_NOT_LINKED
	//   D. B plus brandGuidelinesEnabled:false → VALIDATED OK
	//
	// So two blockers were stacked, and B is this field's. The account has Brand
	// Guidelines on; a Performance Max campaign created under it must link a
	// BUSINESS_NAME and a square LOGO as CAMPAIGN assets — Google's own error text says
	// "linked as a CampaignAsset".
	//
	// The gap is NOT that this service cannot build those two assets: pmax_creative.go
	// builds both, `assetFieldBusinessName` and `assetFieldLogo`, with the square logo's
	// geometry bound already enforced. The gap is WHERE and WHEN. They are linked as
	// ASSET-GROUP assets, in the asset group's `googleAds:mutate` at Step 5 —
	// AFTER the Step 2 campaign create this payload is the body of. So satisfying Brand
	// Guidelines needs a campaign-level `campaignAssets:mutate` link AND a reordering of
	// the cascade so the assets exist before the campaign is created; adding the link
	// step alone would still run too late. That is the work this field stands in for.
	//
	// Sending `false` creates the campaign without that enforcement. Do NOT read that as
	// "and it can be switched back on afterwards": Brand Guidelines is not an ordinary
	// mutable campaign field, nothing here has verified what re-enabling it on an existing
	// campaign costs, and this comment will outlive the workaround. Treat the setting as
	// decided at create time. Doing the reordering here is the better answer and is what
	// should replace this field.
	//
	BrandGuidelinesEnabled bool `json:"brandGuidelinesEnabled"`
	// AssetAutomationSettings carries the final-URL-expansion status: OPTED_OUT by default,
	// OPTED_IN only when the caller set PerformanceMaxFinalURLExpansion (#830). The opt-out
	// is what this
	// payload used to spell `urlExpansionOptOut: true` — stopping Performance Max from
	// crawling the site, generating its own landing pages, and spending the event's budget
	// on URLs carrying none of the UTM attribution the data pipeline parses back out.
	//
	// Probe A is that FIELD being gone at v23, removed outright on the campaign and the
	// asset group alike (`googleAdsFields:search` for `%url_expansion%` returns only the
	// reporting view `final_url_expansion_asset_view`). The CONTROL was not removed with
	// it — it moved to `campaign.asset_automation_settings`, verified live and settable at
	// create; see the consts at the top of this file for the two probes that establish it.
	//
	// So this is not a like-for-like rename and must not be read as one: the entry below
	// opts out of ONE asset-automation type, and Google may add others that this payload
	// then leaves at their default.
	//
	// Dropping `omitempty` here is for CONSISTENCY with the scalar above, not for the same
	// reason, and an earlier revision of this comment claimed otherwise. On
	// `BrandGuidelinesEnabled` the tag genuinely decides an outcome: `omitempty` would
	// elide `false` and hand the account's setting the decision. On a repeated field it
	// decides nothing — `encoding/json` writes a nil slice as `null` and an empty one as
	// `[]`, and proto3 JSON reads both exactly as an unset repeated field, which is also
	// what omitting the key does. All three spellings mean "no opt-out". The thing that
	// actually guarantees the status ships is the one-element slice literal at the
	// `campaigns:mutate` call below, and it is pinned by
	// TestCreatePerformanceMaxCampaign_CampaignShape (and, opted in, by
	// TestCreatePerformanceMaxCampaign_FinalURLExpansionOptIn) — so that test, not this tag, is what
	// a future edit has to get past.
	AssetAutomationSettings []assetAutomationSetting `json:"assetAutomationSettings"`
	// StartDateTime/EndDateTime are the same campaign-level v23 fields both other
	// payloads carry, resolved by the same shared preflight. See demandgen.go for why
	// carrying them is a correctness requirement and not a nicety: applyCampaignConfig
	// records the window on the row regardless, so a channel that validated a window
	// and did not send it would make the campaigns table claim a date the campaign
	// does not have.
	StartDateTime string `json:"startDateTime,omitempty"`
	EndDateTime   string `json:"endDateTime,omitempty"`
}

// CreatePerformanceMaxCampaign creates a PAUSED Performance Max campaign: budget →
// campaign → campaign-level geo → campaign-level criteria → campaign-level extensions →
// asset group → asset group signals.
//
// It creates NO AD GROUP AND NO AD, and that is the channel rather than a gap: a
// Performance Max campaign has neither. Its creative is an ASSET GROUP, built by the
// two mutates in pmax_creative.go — the assets, then the group with its links in one
// atomic googleAds:mutate — and the preflight refuses ad groups, keywords and a CPC bid
// rather than dropping them.
//
// The partial-result contract is CreateCampaign's and CreateDemandGenCampaign's,
// unchanged: past the campaign create every failure returns the error ALONGSIDE a
// non-nil *CampaignResult carrying what exists so far, because returning (nil, err)
// would release the orchestrator's claim on a campaign that exists and spends.
func (c *Client) CreatePerformanceMaxCampaign(ctx context.Context, in CampaignInput) (*CampaignResult, error) {
	pf, err := c.preflightCampaignKind(campaignKindPerformanceMax, in)
	if err != nil {
		return nil, err // pre-create: nothing was sent
	}
	// The final-URL expansion status this create sends, the step that records it, and the
	// hedge for a campaign an earlier attempt may have left (#830). See
	// performanceMaxExpansion.
	expansionStatus, expansionStep, expansionHedge := performanceMaxExpansion(pf.pmaxFinalURLExpansion)

	// The asset-group images are downloaded BEFORE the first mutate, exactly as the
	// Demand Gen cascade downloads its creative's, and through the same hardened
	// fetcher. A 404 or an image that misses Google's minimum therefore costs nothing.
	//
	// Guarded on `present` the way Demand Gen and Display guard theirs: with no asset
	// group asked for there are no URLs, and the fetch would be a walk over an empty
	// slot list whose only effect is to spend the caller's deadline before the budget
	// mutate. The guard is also what keeps this call and the Step 5 `pf.pmax.present`
	// arm reading off the SAME condition — fetching unconditionally for a group that is
	// never created is the shape that invites someone to make the two disagree.
	var images []fetchedImage
	if pf.pmax.present {
		images, err = c.fetchSlotImages(ctx, performanceMaxImageSlots, pf.pmax.urls, pf.pmax.resolved)
		if err != nil {
			return nil, imageFetchRefusal(ctx, err) // pre-create: nothing was sent
		}
	}

	campaignName := pf.campaignName
	budgetName := pf.budgetName
	steps := []string{}

	namePartial := func() *CampaignResult {
		return &CampaignResult{
			Platform:           platformGoogleAds,
			AccountLabel:       c.account.Label,
			CustomerID:         c.account.CustomerID,
			CampaignName:       campaignName,
			CampaignBudgetName: budgetName,
			Steps:              steps,
		}
	}

	// Before the first write: a campaign of this name already in the account means a retry
	// of a create that got past the campaign step, and the budget create below would succeed
	// and orphan a second budget (#540). See refuseIfCampaignExists.
	r, err := c.refuseIfCampaignExists(ctx, "performance max", campaignName, pf.identity, namePartial)
	if err != nil {
		if r != nil {
			// The existing campaign may predate the final-URL-expansion opt-out, exactly as
			// on the DUPLICATE_CAMPAIGN_NAME arm below, and this check neither reads nor
			// changes that setting.
			r.Steps = appendNonEmpty(r.Steps, expansionHedge)
		}
		return r, err
	}

	// Step 1: the budget. Channel-agnostic, and non-shared so its name stays this
	// client's idempotency key — see budgetKindFor for why the Performance Max budget
	// takes a channel-specific name segment and Search's does not.
	shared := false
	budgetReq := mutateRequest{Operations: []mutateOperation{{Create: campaignBudgetCreate{
		Name:             budgetName,
		AmountMicros:     pf.amountMicros,
		DeliveryMethod:   "STANDARD",
		ExplicitlyShared: &shared,
	}.withTotal(in.LifetimeBudget)}}}
	budgetResp, err := c.doRequest(ctx, http.MethodPost, c.customerPath("campaignBudgets:mutate"), budgetReq, false)
	// The arms are a single switch rather than `if err != nil { switch }` so the
	// DUPLICATE_NAME arm can resolve to a usable budget instead of only to an error; see
	// reuseBudgetAfterDuplicateName.
	var budgetResource, budgetID string
	switch {
	case err == nil:
		var recovered string
		budgetResource, budgetID, recovered, err = c.budgetFromTotalCreateResponse(ctx, "performance max", budgetName, pf.amountMicros, budgetResp, in.LifetimeBudget)
		if err != nil {
			return namePartial(), err
		}
		steps = append(steps, fmt.Sprintf("Campaign budget created: %s (%s in account currency)", budgetID, budgetAmountLabel(in.Budget, in.LifetimeBudget)))
		if recovered != "" {
			steps = append(steps, recovered)
		}
	case isDuplicateBudgetNameErr(err):
		// FIRST, try to ADOPT the budget holding the name. The reasoning below says this
		// arm is reached only on an UNATTACHED budget; reuseBudgetAfterDuplicateName
		// proves it instead of assuming it, and on proof the dispatch continues onto that
		// budget rather than dead-ending. It matters most on exactly this channel: both
		// 2026-10-16 prod dispatches and the 2026-10-20 retry died at campaigns:mutate
		// here, and each one orphaned a budget whose name then blocked the next attempt.
		resource, id, reuseSteps, reuseErr := c.reuseBudgetForCreate(ctx, budgetName, pf.amountMicros, in.Budget, in.LifetimeBudget)
		if reuseErr == nil {
			budgetResource, budgetID = resource, id
			steps = append(steps, reuseSteps...)
			// No expansion hedge on this path. The hedge below exists because an
			// unprovable campaign MIGHT be sitting under this name; a successful reuse has
			// just proved no campaign references this budget, so there is nothing to warn
			// about.
			break
		}
		// Hedged, one mutate earlier than the campaign arms below, and hedged on a
		// NARROW premise — narrow enough to be worth stating, because the obvious
		// reading of it is wrong twice over.
		//
		// The budget name is this client's idempotency key, so a re-dispatch of the
		// same brief on this channel fails HERE, before campaigns:mutate is attempted.
		// The tempting conclusion — "so the attempt that created this budget may have
		// got past Step 2, leaving a campaign" — does not follow: this budget is
		// created non-shared (`shared := false` above), and a non-shared budget's name
		// SYNCHRONIZES to the campaign name once a campaign attaches to it
		// (campaign.go's `campaignNamePartial` contract, which `internal/dispatch/
		// googleads.go` reconciles by id for exactly this reason). An attempt that got
		// past Step 2 therefore FREED `budgetName`, and this arm would not have been
		// reached at all. Reaching it means an UNATTACHED budget — the orphan shape,
		// which is what the two 2026-10-16 prod dispatches actually left.
		//
		// Nor would the campaign be "a campaign with expansion on": this file now opts
		// out at create (the `AssetAutomationSettings` literal in Step 2), so anything
		// the CURRENT code leaves behind has expansion OFF.
		//
		// What survives both corrections, and is the only reason the step is still
		// appended: the sync is Google's behaviour as this package documents it, not
		// something this service verified, and nothing here has established what
		// happens to a non-shared budget's name if its campaign is later removed. A
		// campaign predating this file's opt-out could also still be sitting under a
		// re-created budget of the original name. Both are narrow, neither is disproved,
		// and the cost of the hedge is one UI check the operator is already being sent
		// to make. The two arms below stay silent because there the budget itself is
		// the open question and the campaign create provably was never reached.
		steps = appendNonEmpty(steps, expansionHedge)
		// BOTH errors are wrapped, and the DUPLICATE_NAME refusal goes FIRST
		// because that order is load-bearing: isDuplicateBudgetNameErr (and every
		// other errors.As predicate) stops at the FIRST *apiError in the chain, so
		// wrapping the reuse failure ahead of it would let an apiError from the
		// lookup READ shadow the duplicate code and cost this failure its precise
		// create-outcome token. carriesUnconfirmedWrite searches the whole chain,
		// so the reuse side is still read for a write that may have landed.
		return namePartial(), fmt.Errorf("google-ads performance max budget %q already exists (DUPLICATE_NAME): %w — and could not be safely reused: %w — a prior attempt likely created it; verify in Google Ads before retrying", budgetName, err, reuseErr)
	case createOutcomeAmbiguous(err):
		// ASK THE ACCOUNT rather than hand the ambiguity to the operator. This arm used to
		// return an id-less partial every time, which classified as
		// CreateOutcomeUnconfirmed and reached the operator as "something may have been
		// created" — while a budget that HAD committed sat unattached in the account, both
		// invisible (a non-shared budget is not in the shared library) and blocking the
		// next retry by name.
		return c.ambiguousBudgetCreateOutcome(ctx, "performance max", budgetName, namePartial, err)
	default:
		return nil, fmt.Errorf("google-ads performance max budget creation failed: %w", err)
	}

	budgetPartial := func() *CampaignResult {
		r := namePartial()
		r.CampaignBudgetID = budgetID
		return r
	}

	if ctxErr := ctx.Err(); ctxErr != nil {
		return budgetPartial(), fmt.Errorf("google-ads performance max creation aborted after budget %s was created or reused (context done before campaign create; the budget may need reconciling): %w", budgetID, ctxErr)
	}

	// Step 2: the campaign, PAUSED like every campaign this client creates.
	campaignReq := mutateRequest{Operations: []mutateOperation{{Create: performanceMaxCampaignCreate{
		Name:                           campaignName,
		Status:                         "PAUSED",
		AdvertisingChannelType:         advertisingChannelPerformanceMax,
		CampaignBudget:                 budgetResource,
		ContainsEuPoliticalAdvertising: euPoliticalAdvertisingNo,
		GeoTargetTypeSetting:           geoTargetTypeSetting{PositiveGeoTargetType: in.positiveGeoTargetType()},
		BrandGuidelinesEnabled:         false,
		AssetAutomationSettings: []assetAutomationSetting{{
			AssetAutomationType:   assetAutomationFinalURLExpansion,
			AssetAutomationStatus: expansionStatus,
		}},
		StartDateTime: pf.startDateTime,
		EndDateTime:   pf.endDateTime,
		// Resolved by the SHARED preflight, which on this channel admits only the four
		// conversion-based strategies — Performance Max has no manual bidding at all.
		biddingFields:  pf.bidding.fields(),
		trackingFields: pf.tracking,
	}}}}
	campaignResp, err := c.doRequest(ctx, http.MethodPost, c.customerPath("campaigns:mutate"), campaignReq, false)
	if err != nil {
		switch {
		case isDuplicateCampaignNameErr(err):
			// Hedged, not omitted: the name is taken, so a campaign by this name exists —
			// created by an attempt that may itself have died before reaching the step below.
			steps = appendNonEmpty(steps, expansionHedge)
			return budgetPartial(), fmt.Errorf("google-ads performance max campaign %q already exists (DUPLICATE_CAMPAIGN_NAME; budget %s in place) — %s: %w", campaignName, budgetID, duplicateCampaignNameHint(pf.identity), err)
		case createOutcomeAmbiguous(err):
			steps = appendNonEmpty(steps, expansionHedge)
			return budgetPartial(), fmt.Errorf("google-ads performance max campaign creation UNCONFIRMED (budget %s in place; campaign %q may exist — verify in Google Ads before retrying): %w", budgetID, campaignName, err)
		default:
			// The one arm that stays silent: a definite non-ambiguous error means no campaign
			// was created, so there is nothing whose expansion setting could be wrong.
			return budgetPartial(), fmt.Errorf("google-ads performance max campaign creation failed (budget %s in place): %w", budgetID, err)
		}
	}
	// PAST THIS LINE THE CAMPAIGN EXISTS. `campaigns:mutate` answered 2xx, so the two
	// failures below are a resource name this client cannot use — not a campaign that was
	// never created. They hand back no CampaignID, which makes these Steps the only thing
	// that tells the operator a billable campaign is out there at all.
	campaignResource, campaignID, err := firstResourceName(campaignResp)
	if err != nil {
		steps = append(steps, expansionStep)
		return budgetPartial(), fmt.Errorf("google-ads performance max campaign creation UNCONFIRMED (budget %s in place; 2xx with no/malformed resource name — verify in Google Ads before retrying): %w", budgetID, err)
	}
	if verr := c.validateCampaignResource(campaignResource); verr != nil {
		steps = append(steps, expansionStep)
		return budgetPartial(), fmt.Errorf("google-ads performance max campaign creation UNCONFIRMED (budget %s in place; malformed campaign resource name %q — verify in Google Ads before retrying): %w", budgetID, campaignResource, verr)
	}
	steps = append(steps, fmt.Sprintf("Campaign created: %s (PAUSED, PERFORMANCE_MAX, %s, %s)", campaignID, pf.bidding.describe(), flightWindowStep(pf.startDateTime, pf.endDateTime)))
	if line := trackingStep(pf.tracking); line != "" {
		steps = append(steps, line)
	}
	// HERE, immediately after the campaign is confirmed, and not down beside the closing
	// step. Every return below this line hands back a campaign that is already billable, and
	// internal/dispatch/googleads.go keeps and persists the claim on a non-nil result — so a
	// partial failure puts an operator in front of exactly these Steps, finishing the geo or
	// asset-group work by hand in the Google Ads UI and launching from there. Appended at the
	// end, this step would reach only the operator least likely to need it. The returns ABOVE
	// this line carry it too, for the same reason: a 2xx with an unusable resource name is
	// still a campaign, and it still carries the expansion status this request sent.
	steps = append(steps, expansionStep)

	res := budgetPartial()
	res.CampaignID = campaignID
	res.GoogleAdsURL = "https://ads.google.com/aw/campaigns?ocid=" + c.account.CustomerID
	res.Steps = steps

	// The identity label (#786), first after the campaign: the step that makes a convention-named
	// campaign recognisably this brief and slot's own. A failure returns the campaign as a partial
	// with nothing else built on it. See labelCreatedCampaign.
	if labelStep, labelErr := c.labelCreatedCampaign(ctx, "performance max", campaignResource, campaignID, pf.identity); labelErr != nil {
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

	// Step 3: geo. CAMPAIGN-level here, like Search — so this is the Search call, not
	// Demand Gen's ad-group one, and proximity targeting works on this channel for the
	// same reason.
	if !pf.geo.empty() {
		geoIDs, geoErr := c.createCampaignGeoTargeting(ctx, campaignResource, campaignID, pf.geo)
		res.GeoCriterionIDs = geoIDs
		if geoErr != nil {
			return res, geoErr
		}
		steps = append(steps, fmt.Sprintf("Geo targeting applied: %d campaign location criteria (%s)", len(geoIDs), geoStep(in, pf.geo)))
		res.Steps = steps
	}

	// Step 4: the remaining campaign criteria. On this channel the preflight has
	// already narrowed these to languages, ad schedules, device EXCLUSIONS (#500) and, behind
	// GOOGLE_ADS_PMAX_AGE_EXCLUSIONS_ENABLED, negative age ranges (C10) — a non-zero device
	// bid modifier and gender exclusions are refused. The device exclusions are updates
	// (bidModifier 0) of the four device rows Google created with the campaign above, which
	// is why they can only come after it;
	// they ride in the same atomic campaignCriteria:mutate as the language and schedule
	// creates. A failure here returns the PAUSED campaign alongside the error, like every
	// step past the campaign create. On a definite rejection the error says which kinds did
	// not apply and that the campaign would serve on every device if enabled; on an
	// UNCONFIRMED outcome (transport failure, malformed 2xx, a result naming another row) the
	// batch may have applied, so the error says to verify in Google Ads before retrying.
	if !pf.criteria.empty() {
		critIDs, critErr := c.createCampaignTargetingCriteria(ctx, campaignResource, campaignID, pf.criteria)
		res.TargetingCriterionIDs = critIDs
		if critErr != nil {
			return res, critErr
		}
		steps = append(steps, fmt.Sprintf("Campaign targeting applied: %d criteria (%s)", len(critIDs), criteriaStep(pf.criteria)))
		res.Steps = steps
	}

	// Step 4a: campaign-level negative keywords (C7), in one atomic campaignCriteria:mutate,
	// the Search cascade's request. After the criteria and BEFORE the asset group, for the
	// reason Step 4b gives: a failure leaves no group, and the error says so. Absent, nothing
	// is sent, so every create that predates C7 keeps its payload.
	if len(pf.negativeKeywords) > 0 {
		negIDs, negErr := c.createPerformanceMaxNegativeKeywords(ctx, campaignResource, campaignID, pf.negativeKeywords)
		if negErr != nil {
			// %w keeps the chain, so IsOutcomeUnconfirmed still reads an ambiguous outcome.
			return res, fmt.Errorf("%w; the Performance Max asset group was NOT attempted (campaign %s has no asset group)", negErr, campaignID)
		}
		res.NegativeKeywordCriteriaIDs = negIDs
		steps = append(steps, fmt.Sprintf("Negative keywords applied: %d campaign-level exclusions", len(negIDs)))
		res.Steps = steps
	}

	// Step 4b: sitelinks, callouts and structured snippets, linked at the CAMPAIGN level
	// by the same two mutates and the same step sentence the Search cascade uses (#461);
	// the preflight has already refused every other extension type on this channel.
	//
	// BEFORE the asset group, so a failure here leaves no group. That matters because
	// googleAdsActivationGate (internal/dispatch/googleads.go) refuses to activate a
	// Performance Max campaign with no recorded asset group id: a campaign whose
	// extensions failed therefore cannot be un-paused by this service, and the operator
	// re-runs the create or completes both the extensions and the group by hand. The
	// error says the group was not attempted, so nobody goes looking for one.
	if !pf.assets.empty() {
		assetIDs, linkIDs, assetErr := c.createCampaignAssets(ctx, campaignResource, campaignID, pf.assets)
		res.ExtensionAssetIDs = assetIDs
		if assetErr != nil {
			// %w keeps the chain, so IsOutcomeUnconfirmed and every errors.As predicate
			// still read an ambiguous extension outcome as UNCONFIRMED.
			return res, fmt.Errorf("%w; the Performance Max asset group was NOT attempted (campaign %s has no asset group)", assetErr, campaignID)
		}
		res.ExtensionLinkIDs = linkIDs
		steps = append(steps, fmt.Sprintf("Ad extensions applied: %d assets (%s)", len(linkIDs), assetStep(pf.assets)))
		res.Steps = steps
	}

	// Step 4c: the page feed (C11, #1092) — its page assets, PAGE_FEED asset set and links, in
	// one atomic googleAds:mutate. BEFORE the asset group, for the reason Step 4b gives: a
	// failure leaves no group, and the error says so. Absent, nothing is sent.
	if !pf.pageFeed.empty() {
		feedIDs, setID, feedErr := c.createPerformanceMaxPageFeed(ctx, campaignResource, campaignID, campaignName, pf.pageFeed)
		res.PageFeedAssetIDs, res.PageFeedAssetSetID = feedIDs, setID
		if feedErr != nil {
			return res, fmt.Errorf("%w; the Performance Max asset group was NOT attempted (campaign %s has no asset group)", feedErr, campaignID)
		}
		steps = append(steps, pageFeedStep(feedIDs, setID))
		res.Steps = steps
	}

	// The gate Video and Display both carry, and the one this cascade was missing. The
	// campaign exists and is billable from here on, so a context that has already been
	// cancelled must be reported ALONGSIDE the result rather than discovered halfway
	// through the asset-group mutates — where it would strand a group with some of its
	// assets linked and a count the activation gate then has to interpret.
	if ctxErr := ctx.Err(); ctxErr != nil {
		return res, fmt.Errorf("google-ads performance max creation aborted after campaign %s created (context done before asset group create): %w", campaignID, ctxErr)
	}

	// Step 5: the asset group — the assets, then the group with its links in one atomic
	// request (#437). Like the Demand Gen creative step, the asset ids are carried on the
	// result even when the later request failed, so an operator can find assets created
	// with nothing referencing them.
	if pf.pmax.present {
		assetIDs, groupResource, links, agErr := c.createPerformanceMaxAssetGroup(ctx, campaignResource, campaignID, pf.finalURL, pf.pmax, images)
		groupID := ""
		if groupResource != "" {
			groupID = resourceID(groupResource)
		}
		res.CreativeAssetIDs = assetIDs
		res.AssetGroupID = groupID
		// Recorded on BOTH paths, and recorded even when it is zero. The group id is kept
		// when Google answered 2xx but the links could not all be confirmed, so an operator
		// can find the group; the count is what stops the activation gate from reading that
		// same kept id as "ready to serve". On every error path createPerformanceMaxAssetGroup
		// returns 0 — see the field's doc for why zero is the right record for the ambiguous
		// case too.
		res.AssetGroupAssetLinks = &links
		if agErr != nil {
			return res, agErr
		}
		steps = append(steps, fmt.Sprintf("Asset group created: %s (PAUSED, %d asset(s) linked, %s)", groupID, links, performanceMaxCreativeStep(pf.pmax)))
		res.Steps = steps

		// Step 6: the asset group's signals (#461), in one atomic request on the group the
		// step above CONFIRMED. Reached only here: the preflight refuses signals when no
		// group is asked for, and any group failure has already returned. A failure leaves
		// a campaign that can serve — the group and its links exist — so it is returned
		// alongside the result like every step past the campaign create.
		if !pf.pmaxSignals.empty() {
			signalIDs, sigErr := c.createPerformanceMaxSignals(ctx, groupResource, groupID, pf.pmaxSignals)
			res.AssetGroupSignalIDs = signalIDs
			if sigErr != nil {
				return res, sigErr
			}
			steps = append(steps, fmt.Sprintf("Asset group signals applied: %d signal(s) on asset group %s (%s)", len(signalIDs), groupID, performanceMaxSignalStep(pf.pmaxSignals)))
			res.Steps = steps
		}
	}

	steps = append(steps, performanceMaxClosingStep(len(res.GeoCriterionIDs) > 0, res.AssetGroupID != ""))
	res.Steps = steps
	return res, nil
}

// performanceMaxClosingStep states what still has to be done by hand. Both halves are
// conditional for the reason demandGenClosingStep gives: an operator who reads
// "campaign created" and believes it is ready will un-pause a campaign that cannot
// serve. A Performance Max campaign with no asset group is exactly that campaign.
func performanceMaxClosingStep(hasGeo, hasAssetGroup bool) string {
	switch {
	case hasGeo && hasAssetGroup:
		return "Performance Max campaign created — review the asset group and launch in the Google Ads UI"
	case hasAssetGroup:
		return "Performance Max campaign created (no geo targeting set) — add targeting, then review the asset group and launch in the Google Ads UI"
	case hasGeo:
		return "Performance Max campaign created with NO ASSET GROUP — it cannot serve until one is added; build the asset group in the Google Ads UI"
	default:
		return "Performance Max campaign created with NO ASSET GROUP (no geo targeting set) — it cannot serve until one is added; add targeting and build the asset group in the Google Ads UI"
	}
}
