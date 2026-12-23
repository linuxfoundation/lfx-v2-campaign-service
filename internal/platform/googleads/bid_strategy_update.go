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

// Live bid strategy change (G27, #954): read a campaign's bidding strategy and target, and switch
// it between the strategies the create path offers, or change the target, in one campaigns:mutate.
// The strategy sets and target bounds are the create path's (validateBiddingPlan in bidding.go);
// nothing here adds a rule of its own.

// ErrBidStrategyRefused marks a bid strategy campaigns:mutate that Google DEFINITELY refused as a
// bad request (a 400 that is not only CONCURRENT_MODIFICATION, not after a retried 429): nothing
// was changed. Google's own error codes are not surfaced.
var ErrBidStrategyRefused = errors.New("google ads refused the campaign bid strategy")

// Google's campaign.bidding_strategy_type values this client maps to a caller strategy.
const (
	googleBiddingManualCPC               = "MANUAL_CPC"
	googleBiddingTargetSpend             = "TARGET_SPEND"
	googleBiddingMaximizeConversions     = "MAXIMIZE_CONVERSIONS"
	googleBiddingTargetCPA               = "TARGET_CPA"
	googleBiddingMaximizeConversionValue = "MAXIMIZE_CONVERSION_VALUE"
	googleBiddingTargetROAS              = "TARGET_ROAS"
)

// BidStrategyState is a campaign's current bidding as Google reports it.
type BidStrategyState struct {
	// Status is campaign.status (ENABLED, PAUSED, REMOVED); empty when not reported.
	Status string
	// ChannelType is campaign.advertising_channel_type (SEARCH, DISPLAY, ...); empty when not
	// reported.
	ChannelType string
	// GoogleType is campaign.bidding_strategy_type, verbatim; empty when not reported.
	GoogleType string
	// Portfolio is true when the campaign is governed by a portfolio (shared) bid strategy
	// (campaign.bidding_strategy is set). Such a campaign is never switched here.
	Portfolio bool
	// Strategy is the caller vocabulary (bidding.go) for GoogleType and its target: target-cpa
	// for MAXIMIZE_CONVERSIONS with a target CPA or the standalone TARGET_CPA, target-roas for
	// MAXIMIZE_CONVERSION_VALUE with a target ROAS or the standalone TARGET_ROAS. Empty for a
	// strategy the live change does not offer (for example TARGET_IMPRESSION_SHARE, create-only
	// behind GOOGLE_ADS_TARGET_IMPRESSION_SHARE_ENABLED, C27, or MANUAL_CPM, create-only behind
	// GOOGLE_ADS_DISPLAY_VIEWABLE_CPM_ENABLED, C27 part 2) or a portfolio.
	Strategy string
	// TargetCPAMicros is the target CPA in micros of the account currency; 0 when none.
	TargetCPAMicros int64
	// TargetROAS is the target ROAS ratio; 0 when none.
	TargetROAS float64
}

// gaqlBidStrategyRow is one row of the bid strategy read. Pointers keep "absent" apart from zero.
type gaqlBidStrategyRow struct {
	Campaign struct {
		ID                     *string `json:"id"`
		ResourceName           *string `json:"resourceName"`
		Status                 *string `json:"status"`
		AdvertisingChannelType *string `json:"advertisingChannelType"`
		BiddingStrategyType    *string `json:"biddingStrategyType"`
		BiddingStrategy        *string `json:"biddingStrategy"`
		MaximizeConversions    *struct {
			TargetCpaMicros *string `json:"targetCpaMicros"`
		} `json:"maximizeConversions"`
		TargetCpa *struct {
			TargetCpaMicros *string `json:"targetCpaMicros"`
		} `json:"targetCpa"`
		MaximizeConversionValue *struct {
			TargetRoas *float64 `json:"targetRoas"`
		} `json:"maximizeConversionValue"`
		TargetRoas *struct {
			TargetRoas *float64 `json:"targetRoas"`
		} `json:"targetRoas"`
	} `json:"campaign"`
}

// bidStrategyQueryFields is the SELECT list of GetCampaignBidStrategy. VERSION-SCOPED to
// googleAdsAPIVersion: re-check it against the field reference on every bump. Every field is
// Selectable at v26, target_cpa.* and target_roas.* included (#996; see settingsQueryFields).
const bidStrategyQueryFields = "campaign.id, campaign.resource_name, campaign.status, " +
	"campaign.advertising_channel_type, campaign.bidding_strategy_type, campaign.bidding_strategy, " +
	"campaign.maximize_conversions.target_cpa_micros, campaign.target_cpa.target_cpa_micros, " +
	"campaign.maximize_conversion_value.target_roas, campaign.target_roas.target_roas"

// GetCampaignBidStrategy reads a campaign's bidding strategy and target. A pure read. Returns
// (nil, nil) when Google holds no such campaign (REMOVED ones are included, so the caller can
// refuse them by status), and an error for any response that cannot be trusted.
func (c *Client) GetCampaignBidStrategy(ctx context.Context, campaignID string) (*BidStrategyState, error) {
	if err := c.validateAccountIDs(); err != nil {
		return nil, err
	}
	if err := ValidateCampaignID(campaignID); err != nil {
		return nil, err
	}
	query := "SELECT " + bidStrategyQueryFields + " FROM campaign WHERE campaign.id = " + campaignID +
		" AND campaign.status IN ('" + StatusEnabled + "', '" + StatusPaused + "', '" + StatusRemoved + "')"
	rows, err := c.gaqlSearch(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("google-ads campaign bid strategy: %w", err)
	}
	if len(rows) == 0 {
		return nil, nil
	}
	if len(rows) > 1 {
		return nil, fmt.Errorf("google-ads campaign bid strategy: expected at most 1 row for campaign %s, got %d; refusing to trust this response", campaignID, len(rows))
	}
	raw := rows[0]
	if !utf8.Valid(raw) || hasUnpairedSurrogateEscape(raw) || hasDuplicateKeys(raw) {
		return nil, fmt.Errorf("google-ads campaign bid strategy: the row for campaign %s cannot be decoded intact; refusing to trust it", campaignID)
	}
	var row gaqlBidStrategyRow
	if err := json.Unmarshal(raw, &row); err != nil {
		return nil, fmt.Errorf("google-ads campaign bid strategy: decode row: %w", err)
	}
	// Identity: both fields, whenever present, must name the requested campaign.
	if row.Campaign.ID != nil && *row.Campaign.ID != campaignID {
		return nil, fmt.Errorf("google-ads campaign bid strategy: asked for campaign %s, the row reports %q", campaignID, *row.Campaign.ID)
	}
	if row.Campaign.ResourceName != nil && c.campaignIDFromResourceName(*row.Campaign.ResourceName) != campaignID {
		return nil, fmt.Errorf("google-ads campaign bid strategy: asked for campaign %s, the row's resource name is %q", campaignID, *row.Campaign.ResourceName)
	}
	if row.Campaign.ID == nil && row.Campaign.ResourceName == nil {
		return nil, fmt.Errorf("google-ads campaign bid strategy: the row for campaign %s carries no identity; refusing to trust it", campaignID)
	}

	st := &BidStrategyState{
		Status:      strings.TrimSpace(deref(row.Campaign.Status)),
		ChannelType: strings.TrimSpace(deref(row.Campaign.AdvertisingChannelType)),
		GoogleType:  strings.TrimSpace(deref(row.Campaign.BiddingStrategyType)),
		Portfolio:   strings.TrimSpace(deref(row.Campaign.BiddingStrategy)) != "",
	}
	parseMicros := func(p *string) (int64, error) {
		if p == nil {
			return 0, nil
		}
		v, perr := parseSettingsInt(*p)
		if perr != nil || v < 0 {
			return 0, fmt.Errorf("google-ads campaign bid strategy: campaign %s reports an unreadable target CPA", campaignID)
		}
		return v, nil
	}
	readROAS := func(p *float64) (float64, error) {
		if p == nil {
			return 0, nil
		}
		if *p < 0 || math.IsNaN(*p) || math.IsInf(*p, 0) {
			return 0, fmt.Errorf("google-ads campaign bid strategy: campaign %s reports an unreadable target ROAS", campaignID)
		}
		return *p, nil
	}
	switch st.GoogleType {
	case googleBiddingManualCPC:
		st.Strategy = biddingManualCPC
	case googleBiddingTargetSpend:
		st.Strategy = biddingMaximizeClicks
	case googleBiddingMaximizeConversions:
		st.Strategy = biddingMaximizeConversions
		if row.Campaign.MaximizeConversions != nil {
			if st.TargetCPAMicros, err = parseMicros(row.Campaign.MaximizeConversions.TargetCpaMicros); err != nil {
				return nil, err
			}
		}
		if st.TargetCPAMicros != 0 {
			st.Strategy = biddingTargetCPA
		}
	case googleBiddingTargetCPA:
		st.Strategy = biddingTargetCPA
		if row.Campaign.TargetCpa != nil {
			if st.TargetCPAMicros, err = parseMicros(row.Campaign.TargetCpa.TargetCpaMicros); err != nil {
				return nil, err
			}
		}
	case googleBiddingMaximizeConversionValue:
		st.Strategy = biddingMaximizeConversionValue
		if row.Campaign.MaximizeConversionValue != nil {
			if st.TargetROAS, err = readROAS(row.Campaign.MaximizeConversionValue.TargetRoas); err != nil {
				return nil, err
			}
		}
		if st.TargetROAS != 0 {
			st.Strategy = biddingTargetROAS
		}
	case googleBiddingTargetROAS:
		st.Strategy = biddingTargetROAS
		if row.Campaign.TargetRoas != nil {
			if st.TargetROAS, err = readROAS(row.Campaign.TargetRoas.TargetRoas); err != nil {
				return nil, err
			}
		}
	}
	if st.Portfolio {
		st.Strategy = ""
	}
	return st, nil
}

// deref returns *p, or "" for nil.
func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// campaignKindForChannel maps campaign.advertising_channel_type to the create path's campaign
// kind, whose strategy set validateBiddingPlan applies. ok is false for a channel the create path
// does not make.
func campaignKindForChannel(channelType string) (string, bool) {
	switch channelType {
	case advertisingChannelSearch:
		return campaignKindSearch, true
	case advertisingChannelDemandGen:
		return campaignKindDemandGen, true
	case advertisingChannelPerformanceMax:
		return campaignKindPerformanceMax, true
	case advertisingChannelVideo:
		return campaignKindVideo, true
	case advertisingChannelDisplay:
		return campaignKindDisplay, true
	}
	return "", false
}

// AllowedBidStrategies is the sorted set of strategies the live bid strategy change accepts on
// this channel (advertising_channel_type), or nil for a channel it does not make. dgTargetROAS is
// GOOGLE_ADS_DG_TARGET_ROAS_ENABLED (C8), which adds target-roas on Demand Gen. On Display it
// excludes manual CPC even where a create accepted it (GOOGLE_ADS_DISPLAY_MANUAL_CPC_ENABLED,
// C9), so a manual-CPC Display campaign's current strategy is not among them.
func AllowedBidStrategies(channelType string, dgTargetROAS bool) []string {
	kind, ok := campaignKindForChannel(channelType)
	if !ok {
		return nil
	}
	return sortedKeys(biddingStrategiesFor(kind, dgTargetROAS))
}

// biddingStrategiesFor is validateBiddingPlan's per-kind set.
func biddingStrategiesFor(kind string, dgTargetROAS bool) map[string]bool {
	switch kind {
	case campaignKindDemandGen:
		return demandGenStrategies(dgTargetROAS)
	case campaignKindPerformanceMax:
		return performanceMaxBiddingStrategies
	case campaignKindVideo:
		return videoBiddingStrategies
	case campaignKindDisplay:
		return displayBiddingStrategies
	default:
		return searchBiddingStrategies
	}
}

// BidStrategyPlan is a validated live bid strategy change.
type BidStrategyPlan struct {
	plan biddingPlan
}

// Strategy is the plan's strategy in the vocabulary GetCampaignBidStrategy reads back:
// maximize-conversions with a target CPA is target-cpa, and maximize-conversion-value with a
// target ROAS is target-roas, since Google stores both pairs as the same state.
func (p BidStrategyPlan) Strategy() string {
	switch {
	case p.plan.strategy == biddingMaximizeConversions && p.plan.targetCPAMicros != 0:
		return biddingTargetCPA
	case p.plan.strategy == biddingMaximizeConversionValue && p.plan.targetROAS != 0:
		return biddingTargetROAS
	}
	return p.plan.strategy
}

// TargetCPAMicros is the target CPA in micros; 0 when none.
func (p BidStrategyPlan) TargetCPAMicros() int64 { return p.plan.targetCPAMicros }

// TargetROAS is the target ROAS ratio; 0 when none.
func (p BidStrategyPlan) TargetROAS() float64 { return p.plan.targetROAS }

// Matches reports whether the campaign already bids exactly as planned, so no write is needed.
func (p BidStrategyPlan) Matches(st *BidStrategyState) bool {
	return st != nil && !st.Portfolio && st.Strategy == p.Strategy() &&
		st.TargetCPAMicros == p.plan.targetCPAMicros && st.TargetROAS == p.plan.targetROAS
}

// PlanBidStrategyChange validates a live change against the create path's rules for the
// campaign's channel (validateBiddingPlan): the channel's strategy set, a target only on a
// strategy that carries one, the target-bearing names requiring theirs, and the target bounds.
// strategy must be named (no channel default is substituted on a live change). dgTargetROAS is
// GOOGLE_ADS_DG_TARGET_ROAS_ENABLED (C8): on, a Demand Gen campaign takes target-roas, sent as
// the standalone targetRoas exactly as the create path sends it. The returned error's text is
// service-authored and safe to return to a caller.
func PlanBidStrategyChange(channelType, strategy string, targetCPA, targetROAS float64, dgTargetROAS bool) (BidStrategyPlan, error) {
	kind, ok := campaignKindForChannel(channelType)
	if !ok {
		return BidStrategyPlan{}, fmt.Errorf("google-ads: this client does not change the bid strategy of a %q campaign", capForError(channelType))
	}
	if strings.TrimSpace(strategy) == "" {
		return BidStrategyPlan{}, errors.New("google-ads: name the bidding strategy to set")
	}
	// A known strategy the channel does not take gets the live change's own sentence: the create
	// path's speaks of budgets and of creating another campaign.
	name := strings.ToLower(strings.TrimSpace(strategy))
	if allowed := biddingStrategiesFor(kind, dgTargetROAS); knownBiddingStrategies[name] && !allowed[name] {
		return BidStrategyPlan{}, fmt.Errorf("google-ads: the %q bidding strategy is not offered on %s campaigns; choose one of: %s",
			name, strings.ToLower(channelType), strings.Join(sortedKeys(allowed), ", "))
	}
	// The customer id only qualifies conversion actions, and a live change sends none.
	plan, err := validateBiddingPlan(kind, "", CampaignInput{BiddingStrategy: strategy, TargetCPA: targetCPA, TargetROAS: targetROAS, DemandGenTargetROAS: dgTargetROAS})
	if err != nil {
		return BidStrategyPlan{}, err
	}
	return BidStrategyPlan{plan: plan}, nil
}

// campaignBidStrategyUpdate is the campaigns:mutate update payload: the resource name and the
// one strategy field (biddingFields' oneof invariant).
type campaignBidStrategyUpdate struct {
	ResourceName string `json:"resourceName"`
	biddingFields
}

// bidStrategyUpdateMask names the oneof member the plan sets, always by a leaf field: Google
// refuses a mask that names a message with subfields for an update (FIELD_HAS_SUBFIELDS), and
// manual_cpc and target_spend both have subfields even though this client sends none of them.
// Each leaf is omitted from the body, which Google reads as cleared (no enhanced CPC, no CPC
// ceiling, no target), so the mask covers the target whether it is set or cleared.
func bidStrategyUpdateMask(f biddingFields) string {
	switch {
	case f.ManualCPC != nil:
		return "manual_cpc.enhanced_cpc_enabled"
	case f.TargetSpend != nil:
		return "target_spend.cpc_bid_ceiling_micros"
	case f.TargetCpa != nil:
		return "target_cpa.target_cpa_micros"
	case f.TargetRoas != nil:
		return "target_roas.target_roas"
	case f.MaximizeConversions != nil:
		return "maximize_conversions.target_cpa_micros"
	case f.MaximizeConversionValue != nil:
		return "maximize_conversion_value.target_roas"
	}
	return ""
}

// UpdateCampaignBidStrategy sets an existing campaign's bidding strategy and target to plan in
// ONE campaigns:mutate, the plan's strategy field and nothing else. The caller has read the
// campaign on this connection, refused a REMOVED or portfolio one, and planned against its
// channel. Sent idempotent: re-applying the same strategy converges. A definite 400 wraps
// ErrBidStrategyRefused; a failure after a 429 retry, a transport failure or an unusable 2xx is
// UNCONFIRMED (IsOutcomeUnconfirmed).
//
// NOT probed live: the update masks are from Google's field-mask rules and the create payload
// shapes, and the deployment gate stays off until a probe on a paused campaign passes. The
// dispatcher re-reads the campaign after this call, so a mask Google accepts without selecting
// the new strategy is reported as unconfirmed, never as written.
func (c *Client) UpdateCampaignBidStrategy(ctx context.Context, campaignID string, plan BidStrategyPlan) error {
	if err := c.validateAccountIDs(); err != nil {
		return err
	}
	id := strings.TrimSpace(campaignID)
	if err := ValidateCampaignID(id); err != nil {
		return err
	}
	f := plan.plan.fields()
	mask := bidStrategyUpdateMask(f)
	if mask == "" {
		return fmt.Errorf("google-ads: campaign %s bid strategy update has no strategy to send", id)
	}
	resource := "customers/" + c.account.CustomerID + "/campaigns/" + id
	req := mutateRequest{Operations: []mutateOperation{{
		Update:     campaignBidStrategyUpdate{ResourceName: resource, biddingFields: f},
		UpdateMask: mask,
	}}}
	body, retries, err := c.doRequestCounted(ctx, http.MethodPost, c.customerPath("campaigns:mutate"), req, true)
	if err != nil {
		err = retriedUnconfirmed("campaign bid strategy update", retries,
			fmt.Errorf("google-ads campaign %s bid strategy update failed: %w", id, err))
		var ae *apiError
		if !IsOutcomeUnconfirmed(err) && errors.As(err, &ae) && ae.StatusCode == http.StatusBadRequest &&
			!onlyConcurrentModification(ae.ErrorCodes) {
			return fmt.Errorf("%w: %w", ErrBidStrategyRefused, err)
		}
		return err
	}
	if hasDuplicateKeys(body) {
		return &unconfirmedBidStrategyMutateError{err: fmt.Errorf("google-ads campaign %s bid strategy update was acknowledged with a response that declares a key twice", id)}
	}
	var mr mutateResponse
	if uErr := json.Unmarshal(body, &mr); uErr != nil || len(mr.Results) != 1 {
		return &unconfirmedBidStrategyMutateError{err: fmt.Errorf("google-ads campaign %s bid strategy update was acknowledged with %d results for one operation", id, len(mr.Results))}
	}
	rn, rid, err := firstResourceName(body)
	if err != nil {
		return &unconfirmedBidStrategyMutateError{err: fmt.Errorf("google-ads campaign %s bid strategy update returned an unusable response: %w", id, err)}
	}
	if vErr := c.validateResourceKind("campaigns", rn, true); vErr != nil {
		return &unconfirmedBidStrategyMutateError{err: fmt.Errorf("google-ads campaign %s bid strategy update was acknowledged with an untrustworthy resource: %w", id, vErr)}
	}
	if rid != id {
		return &unconfirmedBidStrategyMutateError{err: fmt.Errorf("google-ads campaign %s bid strategy update was acknowledged for a different resource %q", id, rn)}
	}
	return nil
}

// unconfirmedBidStrategyMutateError marks a bid strategy mutate Google accepted but did not
// acknowledge usably: the change may have been applied.
type unconfirmedBidStrategyMutateError struct{ err error }

func (e *unconfirmedBidStrategyMutateError) Error() string     { return e.err.Error() }
func (e *unconfirmedBidStrategyMutateError) Unwrap() error     { return e.err }
func (e *unconfirmedBidStrategyMutateError) Unconfirmed() bool { return true }
