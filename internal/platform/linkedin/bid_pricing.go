// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"golang.org/x/text/currency"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/identityjson"
)

// Suggested bid before create (#1005, LinkedIn brief LC11 part 2). LinkedIn's Ad Budget Pricing
// finder (Ads Reporting › Ad Budget Pricing, li-lms-2026-11, encoded sample request):
//
//	GET /rest/adBudgetPricing?account=urn%3Ali%3AsponsoredAccount%3A1245678&bidType=CPM&optimizationTargetType=MAX_CLICK&objectiveType=WEBSITE_VISIT&campaignType=SPONSORED_INMAILS&matchType=EXACT&q=criteriaV2&targetingCriteria=(include:(and:List((or:(urn%3Ali%3AadTargetingFacet%3AstaffCountRanges:List(urn%3Ali%3AstaffCountRange%3A%28501%2C1000%29))))))&dailyBudget=(amount:300,currencyCode:USD)
//
// answers one element of bidLimits{min,max}, suggestedBid{default,min,max} and
// dailyBudgetLimits{default,min,max}, each a Money Amount {"amount":"7.10","currencyCode":"USD"}.
// account, bidType, campaignType, currency, matchType and targetingCriteria are required;
// objectiveType, optimizationTargetType and dailyBudget are optional. It needs r_ads or rw_ads and
// an ad account role (VIEWER and up) for the token's member on the account.
//
// Every parameter but the account comes from the create's own code: the targeting criteria from
// ForecastTargetingCriteria, the campaign type from campaignTypeFor, and the bid type (the plan's
// costType), objectiveType and optimizationTargetType from createBidding, the create's bidding
// decision. So the price is asked for the campaign the create would make, and the same input is
// refused with the same sentence. matchType is EXACT and currency USD: the create sends neither
// Audience Expansion by default nor any currency but USD.

// pricingManualBid stands in for a manual create's bid when pricing it: the bid is what the price
// informs, so none is known yet. createBidding reads a manual bid only to choose the manual plan
// (costType CPC, optimizationTargetType NONE) and to write unitCost, which pricing never sends.
const pricingManualBid = 1.00

// pricingMatchType and pricingCurrency are the matchType and currency every pricing read sends.
const (
	pricingMatchType = "EXACT"
	pricingCurrency  = "USD"
)

// BidPricingInput is the bidding a create would choose, in this package's own vocabulary:
// Format as NormalizeFormat takes it, Objective a LinkedIn objectiveType constant or "" (the
// strategy decides), AwarenessGoal as the create takes it, Manual for a manual bid, and
// DailyBudgetUSD the daily budget LinkedIn sizes the suggestion for (nil: none sent; any value,
// 0 included, is checked as a create's daily budget).
type BidPricingInput struct {
	Format         string
	Objective      string
	AwarenessGoal  string
	Manual         bool
	DailyBudgetUSD *float64
}

// BidPricingQuery is a validated pricing request: the enum values and the daily budget's wire
// amount ("" when none) PrepareBidPricing chose.
type BidPricingQuery struct {
	CampaignType           string
	BidType                string
	ObjectiveType          string
	OptimizationTargetType string
	DailyBudget            string
}

// PrepareBidPricing decides the pricing request for in with the create's own rules: NormalizeFormat,
// createBidding (the document objective, engagement and brand awareness rules, campaignBiddingFor)
// and the text format's manual-only rule. Every refusal is a domain.PreflightRefusal with the
// create's sentence. A daily budget follows ValidateBudgetAmount's daily rules.
func PrepareBidPricing(in BidPricingInput) (BidPricingQuery, error) {
	format, err := NormalizeFormat(in.Format)
	if err != nil {
		return BidPricingQuery{}, domain.WrapPreflightRefusal(err)
	}
	var manualBid float64
	if in.Manual {
		manualBid = pricingManualBid
	}
	// A video views price is for the video create it names: no creative is known yet, so the video
	// the create must carry is taken as given.
	_, plan, err := createBidding(format, in.Objective, in.AwarenessGoal, in.Objective == ObjectiveVideoView, manualBid, 0)
	if err != nil {
		return BidPricingQuery{}, err
	}
	// After the bidding, in the create's order (ValidateLeadGen, then the text rule), so a request
	// failing more than one gets the create's refusal. The lead gen form itself is not required:
	// the price does not depend on it.
	if plan.objectiveType == ObjectiveLeadGeneration {
		if lerr := leadGenFormatError(format); lerr != nil {
			return BidPricingQuery{}, domain.WrapPreflightRefusal(lerr)
		}
	}
	if format == FormatText && !in.Manual {
		return BidPricingQuery{}, domain.WrapPreflightRefusal(errTextNeedsManualBid())
	}
	costType, _ := plan.fields["costType"].(string)
	if costType == "" {
		return BidPricingQuery{}, errors.New("linkedin: bidding plan has no costType")
	}
	q := BidPricingQuery{
		CampaignType:           campaignTypeFor(format),
		BidType:                costType,
		ObjectiveType:          plan.objectiveType,
		OptimizationTargetType: plan.optimizationTarget,
	}
	if in.DailyBudgetUSD != nil {
		wire, _, berr := ValidateBudgetAmount(*in.DailyBudgetUSD, false)
		if berr != nil {
			return BidPricingQuery{}, domain.WrapPreflightRefusal(berr)
		}
		q.DailyBudget = wire
	}
	return q, nil
}

// createBidding is the create's bidding decision (CreateCampaign), shared with PrepareBidPricing:
// the document objective (documentObjective), the engagement rules (ValidateEngagement), brand
// awareness (ValidateBrandAwareness, brandAwarenessBidding), video views (ValidateVideoViews, with
// video saying the create carries a video), every other objective's
// campaignBiddingFor, and the automatic target (withTargetCost). format is normalised. It returns
// the objective the create proceeds with (a document create's default filled in) and the plan.
// Every refusal is a domain.PreflightRefusal.
func createBidding(format, objective, awarenessGoal string, video bool, manualBid, targetCost float64) (string, campaignBiddingPlan, error) {
	var err error
	if format == FormatDocument {
		if objective, err = documentObjective(objective); err != nil {
			return "", campaignBiddingPlan{}, domain.WrapPreflightRefusal(err)
		}
	} else if objective == ObjectiveEngagement {
		if err := ValidateEngagement(format, manualBid, targetCost); err != nil {
			return "", campaignBiddingPlan{}, domain.WrapPreflightRefusal(err)
		}
	}
	// Brand awareness (#983): the goal, format and automatic bidding, before any POST. A goal named
	// with any other objective is refused rather than dropped, whichever objective that is.
	if awarenessGoal != "" && objective != ObjectiveBrandAwareness {
		return "", campaignBiddingPlan{}, domain.WrapPreflightRefusal(fmt.Errorf("%w: %s is used only with objective %s", ErrBrandAwarenessInvalid, FieldAwarenessGoal, ObjectiveBrandAwareness))
	}
	var bidding campaignBiddingPlan
	switch objective {
	case ObjectiveBrandAwareness:
		if err := ValidateBrandAwareness(format, awarenessGoal, manualBid, targetCost); err != nil {
			return "", campaignBiddingPlan{}, domain.WrapPreflightRefusal(err)
		}
		bidding = brandAwarenessBidding(awarenessGoal)
	case ObjectiveVideoView:
		// Video views (#1000): a video create, automatic only, before any POST.
		if err := ValidateVideoViews(format, video, manualBid, targetCost); err != nil {
			return "", campaignBiddingPlan{}, domain.WrapPreflightRefusal(err)
		}
		bidding = videoViewsBidding()
	default:
		bidding, err = campaignBiddingFor(manualBid, objective, format)
		if err != nil {
			// ValidateBidAmount's sentences are service-authored and numeric-only (issue #208), and
			// campaignBidding's objective sentences name only this package's constants.
			return "", campaignBiddingPlan{}, domain.WrapPreflightRefusal(err)
		}
	}
	// Automatic bidding's optional target (#674), checked before any POST like the bid. Its
	// sentences are service-authored and numeric-only, as ValidateBidAmount's are.
	if bidding, err = withTargetCost(bidding, targetCost); err != nil {
		return "", campaignBiddingPlan{}, domain.WrapPreflightRefusal(err)
	}
	return objective, bidding, nil
}

// errTextNeedsManualBid is the create's refusal of a text create without a manual bid.
func errTextNeedsManualBid() error {
	return fmt.Errorf("%w: a text create requires manual bidding: LinkedIn Text Ads support only a manual bid (optimizationTargetType NONE)", ErrFormatInvalid)
}

// Money is one Money Amount of a pricing answer, as LinkedIn sent it: Amount a decimal string
// ("7.10"), CurrencyCode an ISO-4217 code.
type Money struct {
	Amount       string `json:"amount"`
	CurrencyCode string `json:"currencyCode"`
}

// BidPricing is one adBudgetPricing answer. A value LinkedIn leaves out is nil, never a zero.
type BidPricing struct {
	SuggestedBidDefault *Money
	SuggestedBidMin     *Money
	SuggestedBidMax     *Money
	BidLimitMin         *Money
	BidLimitMax         *Money
	DailyBudgetDefault  *Money
	DailyBudgetMin      *Money
	DailyBudgetMax      *Money
}

// bidPricingResponse is the adBudgetPricing body.
type bidPricingResponse struct {
	Elements *[]struct {
		BidLimits *struct {
			Min *Money `json:"min"`
			Max *Money `json:"max"`
		} `json:"bidLimits"`
		SuggestedBid *struct {
			Default *Money `json:"default"`
			Min     *Money `json:"min"`
			Max     *Money `json:"max"`
		} `json:"suggestedBid"`
		DailyBudgetLimits *struct {
			Default *Money `json:"default"`
			Min     *Money `json:"min"`
			Max     *Money `json:"max"`
		} `json:"dailyBudgetLimits"`
	} `json:"elements"`
}

// moneyAmountRE is a non-negative decimal as LinkedIn writes amounts ("4.0", "1000000.00").
var moneyAmountRE = regexp.MustCompile(`^[0-9]{1,15}(\.[0-9]{1,6})?$`)

// currencyCodeRE is the shape of an ISO-4217 code; isISOCurrency also checks it is a known one.
var currencyCodeRE = regexp.MustCompile(`^[A-Z]{3}$`)

// isISOCurrency reports whether code is an uppercase ISO-4217 code golang.org/x/text knows.
func isISOCurrency(code string) bool {
	if !currencyCodeRE.MatchString(code) {
		return false
	}
	_, err := currency.ParseISO(code)
	return err == nil
}

// parseBidPricing reads an adBudgetPricing body. A repeated key anywhere refuses it. It needs
// exactly one element (LinkedIn documents one, and two carry nothing to choose between) with at
// least one amount; each amount
// present must be a non-negative decimal string with an ISO-4217 code, or the whole answer is an
// error, so a malformed value is never shown as a price.
func parseBidPricing(body []byte) (BidPricing, error) {
	if err := identityjson.Check(body); err != nil {
		return BidPricing{}, fmt.Errorf("linkedin bid pricing: %w", err)
	}
	var parsed bidPricingResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return BidPricing{}, fmt.Errorf("decode linkedin bid pricing: %w", err)
	}
	if parsed.Elements == nil || len(*parsed.Elements) != 1 {
		return BidPricing{}, errors.New("linkedin bid pricing: a 2xx response without exactly one element")
	}
	el := (*parsed.Elements)[0]
	var out BidPricing
	if b := el.BidLimits; b != nil {
		out.BidLimitMin, out.BidLimitMax = b.Min, b.Max
	}
	if s := el.SuggestedBid; s != nil {
		out.SuggestedBidDefault, out.SuggestedBidMin, out.SuggestedBidMax = s.Default, s.Min, s.Max
	}
	if d := el.DailyBudgetLimits; d != nil {
		out.DailyBudgetDefault, out.DailyBudgetMin, out.DailyBudgetMax = d.Default, d.Min, d.Max
	}
	named := []struct {
		field string
		m     *Money
	}{
		{"suggestedBid.default", out.SuggestedBidDefault}, {"suggestedBid.min", out.SuggestedBidMin}, {"suggestedBid.max", out.SuggestedBidMax},
		{"bidLimits.min", out.BidLimitMin}, {"bidLimits.max", out.BidLimitMax},
		{"dailyBudgetLimits.default", out.DailyBudgetDefault}, {"dailyBudgetLimits.min", out.DailyBudgetMin}, {"dailyBudgetLimits.max", out.DailyBudgetMax},
	}
	present := 0
	for _, n := range named {
		if n.m == nil {
			continue
		}
		present++
		if !moneyAmountRE.MatchString(n.m.Amount) || !isISOCurrency(n.m.CurrencyCode) {
			return BidPricing{}, fmt.Errorf("linkedin bid pricing: elements[0].%s is not a decimal amount with an ISO-4217 currency code", n.field)
		}
	}
	if present == 0 {
		return BidPricing{}, errors.New("linkedin bid pricing: elements[0] carries no amount")
	}
	return out, nil
}

// BidPricing asks LinkedIn for the bid limits, suggested bid and daily budget limits of a campaign
// on accountID (a bare sponsoredAccount id) with criteria (ForecastTargetingCriteria's output) and
// q (PrepareBidPricing's output). Sent ONCE (withSendOnce), as AudienceCount is. A pure read.
func (c *Client) BidPricing(ctx context.Context, accountID string, criteria map[string]any, q BidPricingQuery) (BidPricing, error) {
	if !ValidAccountID(accountID) {
		return BidPricing{}, errors.New("linkedin bid pricing: the ad account id is not a positive 64-bit integer")
	}
	encoded, err := restliValue(criteria)
	if err != nil {
		return BidPricing{}, err
	}
	params := map[string]string{
		"q":                      "criteriaV2",
		"account":                accountURN(accountID),
		"bidType":                q.BidType,
		"campaignType":           q.CampaignType,
		"objectiveType":          q.ObjectiveType,
		"optimizationTargetType": q.OptimizationTargetType,
		"matchType":              pricingMatchType,
		"currency":               pricingCurrency,
		"targetingCriteria":      encoded,
	}
	if q.DailyBudget != "" {
		budget, berr := restliValue(map[string]any{"amount": q.DailyBudget, "currencyCode": pricingCurrency})
		if berr != nil {
			return BidPricing{}, berr
		}
		params["dailyBudget"] = budget
	}
	resp, err := c.doRequest(withSendOnce(ctx), http.MethodGet, "adBudgetPricing", nil, params, nil)
	if err != nil {
		return BidPricing{}, fmt.Errorf("read linkedin bid pricing: %w", err)
	}
	return parseBidPricing(resp.raw)
}
