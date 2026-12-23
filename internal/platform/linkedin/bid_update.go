// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"net/http"
	"regexp"
	"strconv"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/identityjson"
)

// ---------------------------------------------------------------------------
// Campaign max bid: write (LFXV2-2665)
//
// WHERE A LINKEDIN BID LIVES. On the CAMPAIGN itself: `unitCost` is "amount to bid (for manual
// bidding), amount which is the target cost (for target cost bidding) ... or cost cap (for cost
// cap bidding)", charged per the campaign's `costType` (CPC, CPM, CPV). Source — LinkedIn
// Marketing API, "Create and Manage Campaigns" (li-lms-2026-09), Campaign Schema and
// "Optimization of Campaigns",
// https://learn.microsoft.com/en-us/linkedin/marketing/integrations/ads/account-structure/create-and-manage-campaigns
// consulted 2026-10-13.
//
// WHEN unitCost IS A MAX CPC. That page lists exactly two optimizationTargetType values that
// "keep a campaign in manual bidding mode" — NONE and ENHANCED_CONVERSION; every MAX_* value
// "activates auto-bidding", TARGET_COST_PER_* target-cost bidding, and CAP_COST_AND_* cost-cap
// bidding (always costType CPM). So a manual max CPC is costType CPC AND optimizationTargetType
// NONE or ENHANCED_CONVERSION — the LinkedIn counterpart of Microsoft's ManualCpc/EnhancedCpc.
// Anything else, or an unreported value, is refused by the dispatcher; this path never sends
// optimizationTargetType or costType, so it cannot switch a strategy.
//
// WHAT THE CREATE PATH SENT BEFORE LFXV2-2665 (campaigns created since send campaignBidding's
// explicit fields). createSponsoredCampaign sent costType CPC with objectiveType
// WEBSITE_CONVERSION and NO optimizationTargetType and NO unitCost. Per the schema the target
// type then defaults to NONE — manual — and unitCost to 0 ("For manual bidding ... if unitCost is
// 0, the campaign does not deliver"). Whether LinkedIn instead applies an objective-based
// automated default to such a campaign is NOT verified against a live account; the dispatcher
// therefore reads the strategy LinkedIn REPORTS and never assumes it.
//
// THE WRITE is a Rest.li PARTIAL_UPDATE of `unitCost` alone ("you can update your campaign bid
// amounts" — same page, "Update a Campaign"), sent ONCE (see withSendOnce).
//
// REFUSAL. A definite 400 is an AMOUNT refusal only when its body is LinkedIn's structured error
// envelope ("Updated Marketing API Error Responses",
// https://learn.microsoft.com/en-us/linkedin/marketing/error-responses, consulted 2026-10-13),
// accepted by identityjson, decoded without error, whose `status` agrees with the HTTP status,
// and whose every input error names fieldPath /Campaign/unitCost/amount with an amount code.
// LinkedIn's text is never surfaced. Every other definite 4xx is a plain definite failure.
// ---------------------------------------------------------------------------

// The bidding setup under which unitCost is a manual max CPC.
const (
	CostTypeCPC                          = "CPC"
	OptimizationTargetNone               = "NONE"
	OptimizationTargetEnhancedConversion = "ENHANCED_CONVERSION"
)

// ManualCPC reports whether the campaign's unitCost is a manual maximum cost per click.
func (s *CampaignSettings) ManualCPC() bool {
	if s == nil || s.CostType == nil || s.OptimizationTargetType == nil || *s.CostType != CostTypeCPC {
		return false
	}
	switch *s.OptimizationTargetType {
	case OptimizationTargetNone, OptimizationTargetEnhancedConversion:
		return true
	}
	return false
}

// The objectives and the automated targets the create path sends (LFXV2-2665, #582).
const (
	ObjectiveWebsiteConversion      = "WEBSITE_CONVERSION"
	ObjectiveWebsiteVisit           = "WEBSITE_VISIT"
	OptimizationTargetMaxClick      = "MAX_CLICK"
	OptimizationTargetMaxConversion = "MAX_CONVERSION"
	costTypeCPM                     = "CPM"
)

// ErrAutomaticConversionsNeedConversion marks a create refused because it asks for automatic
// bidding under the Website conversions objective (MAX_CONVERSION) without naming a conversion
// rule to associate (#582): LinkedIn will not activate such a campaign until one is associated.
var ErrAutomaticConversionsNeedConversion = errors.New("linkedin: automatic bidding for website conversions (MAX_CONVERSION) requires at least one conversion rule to associate")

// campaignBiddingPlan is what a create's bidding choice decides on LinkedIn: the campaign-body
// fields that set the bidding, the objectiveType they require, the optimizationTargetType they
// send (the name-reuse lookup checks it), and the Objective segment of the campaign name (the
// naming convention's fourth segment).
type campaignBiddingPlan struct {
	fields             map[string]any
	objectiveType      string
	optimizationTarget string
	nameObjective      string
	// targetCost is the unitCost amount (USD wire string) an automatic create sends as its target
	// (#674, withTargetCost); "" when none.
	targetCost string
	// costCap is the unitCost amount (USD wire string) a cost cap create sends (#1014,
	// withCostCap); "" when none.
	costCap string
}

// campaignBidding returns the campaign-create bidding for a manual bid (> 0) or automatic (0),
// under the requested objective: "" (the strategy decides, as before #582), ObjectiveWebsiteVisit,
// ObjectiveWebsiteConversion or ObjectiveLeadGeneration (#664, automatic only).
//
// DECISION (2026-10-13, Misha): with no objective named, automatic LinkedIn campaigns optimise for
// CLICKS via WEBSITE_VISIT/MAX_CLICK, because MAX_CONVERSION — the only automated target the
// Website conversions objective allows — needs a conversion association. #582 (2026-11-13) offers
// MAX_CONVERSION as an explicit choice: objective WEBSITE_CONVERSION with automatic bidding, which
// the dispatcher accepts only together with linkedInConfig.conversions, so the association this
// service makes right after the create is the one LinkedIn requires before activation. Sources,
// li-lms-2026-02 (pinned when written; the client pins 202611 since #639; both pages carry the
// same text for every version from li-lms-2025-11 to li-lms-2026-10), consulted 2026-11-13:
//
//   - "Ad Budget Type Allowable Combinations"
//     (https://learn.microsoft.com/en-us/linkedin/marketing/integrations/ads-reporting/ad-budget-pricing-type-combinations?view=li-lms-2026-02),
//     Objective Type Descriptions: row WEBSITE_VISIT allows "NONE, MAX_CLICK, ENHANCED_CONVERSION,
//     TARGET_COST_PER_CLICK, CAP_COST_AND_MAXIMIZE_CLICKS"; row WEBSITE_CONVERSION allows "NONE,
//     ENHANCED_CONVERSION, MAX_CONVERSION". The auto-bidding table's MAX_CONVERSION row ("maximize
//     the campaign's number of conversions and exhaust the daily budget without advertiser
//     specifying bid") lists WEBSITE_CONVERSION among its objectives; MAX_CLICK lists
//     WEBSITE_VISIT, not WEBSITE_CONVERSION. "For auto-bidding campaigns ... the costType is always
//     CPM. The unitCost defaults to 0."
//   - "Create and Manage Campaigns" (Optimization of Campaigns)
//     (https://learn.microsoft.com/en-us/linkedin/marketing/integrations/ads/account-structure/create-and-manage-campaigns?view=li-lms-2026-02),
//     table rows STANDARD_UPDATE | AUTO | MAX_CLICK: costType CPM, Bid Type CPC, conversion tracking
//     optional; STANDARD_UPDATE | AUTO | MAX_CONVERSION: costType CPM, Bid Type CPC, conversion
//     tracking "Required"; STANDARD_UPDATE | CPC | NONE: costType CPC. And: "Campaigns optimizing
//     for MAX_CONVERSION must have a conversion associated with it to be activated. Campaigns of
//     this type should be created and then associated with a conversion before activating." The
//     create sends status PAUSED and associates the conversions next, which is that order.
//
// AUTOMATIC, objective "" or WEBSITE_VISIT: objectiveType WEBSITE_VISIT, optimizationTargetType
// MAX_CLICK, costType CPM, no unitCost. Name segment "Traffic".
//
// AUTOMATIC, objective WEBSITE_CONVERSION (#582; LinkedIn's "Maximum delivery" for Website
// conversions): objectiveType WEBSITE_CONVERSION, optimizationTargetType MAX_CONVERSION, costType
// CPM, no unitCost. Name segment "Conversions". The caller must associate a conversion (CreateCampaign
// refuses it without one, ErrAutomaticConversionsNeedConversion).
//
// MANUAL, objective "" or WEBSITE_CONVERSION: objectiveType WEBSITE_CONVERSION (unchanged from
// before LFXV2-2665), costType CPC, optimizationTargetType NONE ("keeps a campaign in manual
// bidding mode") and unitCost = the bid in USD at whole cents (ValidateBidAmount — refused, never
// rounded) — exactly what CampaignSettings.ManualCPC accepts. Name segment "Conversions".
//
// MANUAL, objective WEBSITE_VISIT (#675): the same manual fields — costType CPC,
// optimizationTargetType NONE, unitCost = the bid — under objectiveType WEBSITE_VISIT, whose
// allowed targets include NONE (Objective Type Descriptions above), and which "Create and Manage
// Campaigns" lists as STANDARD_UPDATE | CPC | NONE: costType CPC. Name segment "Traffic". NONE, as
// on the manual conversions create, is LinkedIn's schema default for optimizationTargetType and
// keeps the campaign in manual bidding mode; sending it explicitly lets the name-reuse lookup and
// the bid lever read the same value. The dispatcher offers it only behind
// LINKEDIN_ADS_TRAFFIC_MANUAL_BID_ENABLED; this package does not read the flag.
//
// Before LFXV2-2665 the body sent costType CPC and NO optimizationTargetType: LinkedIn's NONE
// default with unitCost 0, under which "the campaign does not deliver".
func campaignBidding(manualBid float64, objective string) (campaignBiddingPlan, error) {
	switch objective {
	case "", ObjectiveWebsiteVisit, ObjectiveWebsiteConversion, ObjectiveLeadGeneration, ObjectiveEngagement:
	default:
		return campaignBiddingPlan{}, fmt.Errorf("linkedin: objective %q is not one this service creates; use %s, %s or %s (or %s for a document, image, video or carousel create)", objective, ObjectiveWebsiteVisit, ObjectiveWebsiteConversion, ObjectiveLeadGeneration, ObjectiveEngagement)
	}
	// ENGAGEMENT here is the DOCUMENT plan (#665), a document create's default: automatic only,
	// optimising for reach (MAX_REACH, costType CPM), the Campaign Objectives row for documents.
	// Name segment "Engagement". An image, video or carousel ENGAGEMENT create (#836) never gets
	// here: campaignBiddingFor (engagement.go) builds it as MAX_CLICK ("Engagement clicks").
	if objective == ObjectiveEngagement {
		if manualBid != 0 {
			return campaignBiddingPlan{}, fmt.Errorf("linkedin: objective %s is created with automatic bidding (%s) only; omit the manual bid", ObjectiveEngagement, OptimizationTargetMaxReach)
		}
		return campaignBiddingPlan{
			fields: map[string]any{
				"costType":               costTypeCPM,
				"optimizationTargetType": OptimizationTargetMaxReach,
			},
			objectiveType:      ObjectiveEngagement,
			optimizationTarget: OptimizationTargetMaxReach,
			nameObjective:      "Engagement",
		}, nil
	}
	// LEAD_GENERATION (#664) is created with automatic bidding only: MAX_LEAD, costType CPM, no
	// unitCost. Name segment "Leads". See lead_gen.go for the sources and the decision.
	if objective == ObjectiveLeadGeneration {
		if manualBid != 0 {
			return campaignBiddingPlan{}, fmt.Errorf("linkedin: objective %s is created with automatic bidding (%s) only; omit the manual bid", ObjectiveLeadGeneration, OptimizationTargetMaxLead)
		}
		return campaignBiddingPlan{
			fields: map[string]any{
				"costType":               costTypeCPM,
				"optimizationTargetType": OptimizationTargetMaxLead,
			},
			objectiveType:      ObjectiveLeadGeneration,
			optimizationTarget: OptimizationTargetMaxLead,
			nameObjective:      "Leads",
		}, nil
	}
	if manualBid == 0 {
		if objective == ObjectiveWebsiteConversion {
			return campaignBiddingPlan{
				fields: map[string]any{
					"costType":               costTypeCPM,
					"optimizationTargetType": OptimizationTargetMaxConversion,
				},
				objectiveType:      ObjectiveWebsiteConversion,
				optimizationTarget: OptimizationTargetMaxConversion,
				nameObjective:      "Conversions",
			}, nil
		}
		return campaignBiddingPlan{
			fields: map[string]any{
				"costType":               costTypeCPM,
				"optimizationTargetType": OptimizationTargetMaxClick,
			},
			objectiveType:      ObjectiveWebsiteVisit,
			optimizationTarget: OptimizationTargetMaxClick,
			nameObjective:      "Traffic",
		}, nil
	}
	wire, err := ValidateBidAmount(manualBid)
	if err != nil {
		return campaignBiddingPlan{}, err
	}
	plan := campaignBiddingPlan{
		fields: map[string]any{
			"costType":               CostTypeCPC,
			"optimizationTargetType": OptimizationTargetNone,
			"unitCost":               map[string]any{"amount": wire, "currencyCode": "USD"},
		},
		objectiveType:      ObjectiveWebsiteConversion,
		optimizationTarget: OptimizationTargetNone,
		nameObjective:      "Conversions",
	}
	if objective == ObjectiveWebsiteVisit {
		plan.objectiveType = ObjectiveWebsiteVisit
		plan.nameObjective = "Traffic"
	}
	return plan, nil
}

// manualBiddingTarget reports whether an optimizationTargetType keeps a campaign in manual
// bidding mode (NONE, ENHANCED_CONVERSION — "Create and Manage Campaigns").
func manualBiddingTarget(target string) bool {
	return target == OptimizationTargetNone || target == OptimizationTargetEnhancedConversion
}

// ErrTargetCostNotAutomatic marks a create refused because it names a target cost (#674) with a
// manual bid: a manual campaign's unitCost IS its max CPC, so a target has no field to go to.
var ErrTargetCostNotAutomatic = errors.New("linkedin: a target cost applies to automatic bidding only; a manual campaign's unitCost is its max CPC bid")

// withTargetCost adds an automatic create's target (#674) to its bidding plan: unitCost = the
// amount in USD at whole cents (ValidateTargetCost — refused, never rounded), beside the plan's
// automated optimizationTargetType (MAX_CLICK or MAX_CONVERSION) and costType CPM, both left as
// campaignBidding chose them. target 0 returns the plan unchanged, so a create without a target
// sends exactly what it did before #674. A manual plan is refused (ErrTargetCostNotAutomatic).
//
// THE SHAPE mirrors the marketing team's Campaign Manager campaigns on the CNCF account, read
// 2026-11-26: 873501596 (MAX_CONVERSION, costType CPM, unitCost 10 USD) and 912330026
// (MAX_CLICK, CPM, unitCost 17.88). LinkedIn's documentation ("Create and Manage Campaigns",
// li-lms-2026-10, Campaign Schema and "Optimization of Campaigns") defines unitCost as "amount to
// bid (for manual bidding), amount which is the target cost (for target cost bidding) ... or cost
// cap (for cost cap bidding)", and says the MAX_* auto-bidding targets spend "without an
// advertiser specifying bid", with unitCost defaulting to 0 and "no validations" on it. It does
// NOT describe unitCost on a MAX_* campaign. TARGET_COST_PER_CLICK and CAP_COST_AND_MAXIMIZE_CLICKS
// exist for WEBSITE_VISIT, but WEBSITE_CONVERSION allows neither ("Ad Budget Type Allowable
// Combinations": NONE, ENHANCED_CONVERSION, MAX_CONVERSION), so the one shape that serves both
// objectives, and the one the live campaigns carry, is MAX_* + CPM + unitCost. The optimization
// target is unchanged, so the name-reuse lookup and the bid lever (which refuses every MAX_*
// campaign) treat it as the automatic campaign it is. The dispatcher offers it only behind
// LINKEDIN_ADS_TARGET_COST_ENABLED, until a paused probe create confirms LinkedIn keeps the amount
// as the campaign's target; this package does not read the flag.
func withTargetCost(plan campaignBiddingPlan, target float64) (campaignBiddingPlan, error) {
	if target == 0 {
		return plan, nil
	}
	if manualBiddingTarget(plan.optimizationTarget) {
		return campaignBiddingPlan{}, ErrTargetCostNotAutomatic
	}
	wire, err := ValidateTargetCost(target)
	if err != nil {
		return campaignBiddingPlan{}, err
	}
	fields := make(map[string]any, len(plan.fields)+1)
	for k, v := range plan.fields {
		fields[k] = v
	}
	fields["unitCost"] = map[string]any{"amount": wire, "currencyCode": "USD"}
	plan.fields = fields
	plan.targetCost = wire
	return plan, nil
}

// linkedinMaxBid is the contract's ceiling (service.maxCampaignBid). LinkedIn's own range is
// audience-dependent and LinkedIn's to enforce — its refusal is classified below.
const linkedinMaxBid = 1_000_000.0

// ErrBidAmountInvalid marks a bid refused because of the AMOUNT — by ValidateBidAmount, or by
// LinkedIn's structured refusal of unitCost.amount. Read the sentence with BidAmountReason.
var ErrBidAmountInvalid = errors.New("linkedin: bid amount is not acceptable")

// bidAmountError carries ONLY a client-safe sentence of this service's own.
type bidAmountError struct{ msg string }

func (e *bidAmountError) Error() string { return e.msg }
func (e *bidAmountError) Unwrap() error { return ErrBidAmountInvalid }

// BidAmountReason reports whether err is a bid-amount refusal from this package and, if so,
// returns its sentence — the only text from this path that may be shown to a caller.
func BidAmountReason(err error) (string, bool) {
	var amountErr *bidAmountError
	if errors.As(err, &amountErr) {
		return amountErr.msg, true
	}
	return "", false
}

// ValidateBidAmount returns the exact wire string unitCost.amount is sent as. A LinkedIn amount
// is a decimal string in the account currency, not micro-units; the create path writes USD, and the
// bid lever the campaign's own currency (#821), at whole-cent precision, the precision its budgets use. An amount
// that is not a whole number of cents is REFUSED rather than rounded: rounding would set one bid
// upstream and persist another on the row.
func ValidateBidAmount(amount float64) (string, error) {
	return validateCentAmount(amount, "bid")
}

// ValidateTargetCost is ValidateBidAmount for an automatic create's target cost (#674): the same
// rules — finite, above zero, at most the contract ceiling, a whole number of cents, refused
// rather than rounded — with sentences that name the target cost. LinkedIn applies "no
// validations" to unitCost on an auto-bidding campaign, so this service's own check is the only one.
func ValidateTargetCost(amount float64) (string, error) {
	return validateCentAmount(amount, "target cost")
}

// validateCentAmount holds ValidateBidAmount's rules; noun names the amount in each sentence.
func validateCentAmount(amount float64, noun string) (string, error) {
	switch {
	case math.IsNaN(amount) || math.IsInf(amount, 0) || amount <= 0:
		return "", &bidAmountError{msg: fmt.Sprintf("the %s must be a finite number greater than zero", noun)}
	case amount > linkedinMaxBid:
		return "", &bidAmountError{msg: fmt.Sprintf("the %s %s exceeds the largest %s this service sets on LinkedIn (%s)",
			noun, strconv.FormatFloat(amount, 'f', -1, 64), noun, strconv.FormatFloat(linkedinMaxBid, 'f', -1, 64))}
	}
	cents := math.Round(amount * 100)
	if cents < 1 {
		return "", &bidAmountError{msg: fmt.Sprintf("the %s rounds to zero; the smallest %s this service sets on LinkedIn is 0.01", noun, noun)}
	}
	// WHOLE CENTS, EXACTLY: the canonical two-decimal wire form, parsed back, must be the very
	// float requested. No tolerance — 2.340000001 is refused, not sent as "2.34" while the row
	// persists 2.340000001.
	wire := strconv.FormatFloat(cents/100, 'f', 2, 64)
	if back, err := strconv.ParseFloat(wire, 64); err != nil || back != amount {
		return "", &bidAmountError{msg: fmt.Sprintf("the %s %s is not a whole number of cents; LinkedIn %ss are set in the account currency to two decimal places",
			noun, strconv.FormatFloat(amount, 'f', -1, 64), noun)}
	}
	return wire, nil
}

// sendOnceKey marks a request context whose mutation must not be retried in-call.
type sendOnceKey struct{}

// withSendOnce marks ctx so doRequest does not retry a 429 on it. The bid write uses it: a
// throttle may be reported AFTER LinkedIn applied the write, and a definite refusal returned by a
// retry answers the last attempt, not the first — so without a retry, every throttle comes back
// as the 429 itself, which createOutcomeAmbiguous classifies UNCONFIRMED. The Meta and X bid
// writers take the same route. The targeting typeahead (#585) uses it too, so a throttled
// keystroke fails fast instead of waiting out a backoff.
func withSendOnce(ctx context.Context) context.Context {
	return context.WithValue(ctx, sendOnceKey{}, true)
}

func sendOnce(ctx context.Context) bool {
	v, _ := ctx.Value(sendOnceKey{}).(bool)
	return v
}

// UpdateCampaignUnitCost sets the campaign's unitCost.amount via PARTIAL_UPDATE. It writes the
// AMOUNT only, with currencyCode = currency: the currency the campaign already bids in, which is
// its ad account's (#821). It used to send "USD" whatever the account, which would redenominate a
// bid on a non-USD account. The caller is responsible for having established ManualCPC and read
// the campaign's currency — this function writes what it is told. currency must be an ISO 4217
// code (three upper-case letters) and is refused before anything is sent otherwise.
//
// wire must be the string ValidateBidAmount produced; it is re-validated here, because this
// method is exported and "every caller validated first" would otherwise be a convention.
//
// Errors are returned for the caller to classify with IsOutcomeUnconfirmed: a transport failure,
// 3xx, 429, 5xx or mutating 401 may have applied the bid. A PARTIAL_UPDATE returns no body, so
// the 2xx IS the confirmation (see UpdateCampaignBudget).
func (c *Client) UpdateCampaignUnitCost(ctx context.Context, campaignID, wire, currency string) error {
	if err := c.validateCredentialShape(); err != nil {
		return err
	}
	if model.NormalizeCurrencyCode(currency) == "" {
		return fmt.Errorf("linkedin: bid currency %q is not an ISO 4217 code", currency)
	}
	if err := ValidateCampaignID(campaignID); err != nil {
		return err
	}
	parsed, pErr := strconv.ParseFloat(wire, 64)
	if pErr != nil {
		return fmt.Errorf("linkedin: bid amount %q is not a wire-formatted amount; it must come from ValidateBidAmount", wire)
	}
	if canonical, vErr := ValidateBidAmount(parsed); vErr != nil || canonical != wire {
		return fmt.Errorf("linkedin: bid amount %q is not a wire-formatted amount; it must come from ValidateBidAmount", wire)
	}
	accountID, err := c.resolveAccountID("")
	if err != nil {
		return fmt.Errorf("linkedin: %w", err)
	}
	if !ValidAccountID(accountID) {
		return fmt.Errorf("linkedin: ad account id %q is not a positive 64-bit integer", accountID)
	}
	path := fmt.Sprintf("adAccounts/%s/adCampaigns/%s", accountID, campaignID)
	body := map[string]any{"patch": map[string]any{"$set": map[string]any{
		"unitCost": map[string]any{"amount": wire, "currencyCode": currency},
	}}}
	headers := map[string]string{"X-Restli-Method": "PARTIAL_UPDATE"}
	if _, err := c.doRequest(withSendOnce(ctx), http.MethodPost, path, body, nil, headers, true); err != nil {
		var ae *apiError
		if errors.As(err, &ae) && ae.StatusCode == http.StatusBadRequest && isMutatingMethod(ae.Method) && bidAmountRefused(ae, wire) {
			return &bidAmountError{msg: "LinkedIn refused this max CPC bid for the campaign; it is outside the range LinkedIn accepts for the campaign's audience in the account's currency"}
		}
		return fmt.Errorf("linkedin: update campaign %s unitCost to %s: %w", campaignID, wire, err)
	}
	return nil
}

// errorEnvelope is LinkedIn's structured Marketing API error body. Only what the amount
// classification needs is decoded.
type errorEnvelope struct {
	Status       *int    `json:"status"`
	Code         *string `json:"code"`
	ErrorDetails *struct {
		InputErrors            []inputErrorWire `json:"inputErrors"`
		ConditionalInputErrors []inputErrorWire `json:"conditionalInputErrors"`
	} `json:"errorDetails"`
}

type inputErrorWire struct {
	Code  string `json:"code"`
	Input struct {
		InputPath struct {
			FieldPath string `json:"fieldPath"`
		} `json:"inputPath"`
		Value *struct {
			DecimalValue *string `json:"decimalValue"`
		} `json:"value"`
	} `json:"input"`
}

// unitCostFieldPath is the fieldPath LinkedIn's envelope uses for the bid amount (the
// documented form is "/Campaign/<field>/<subfield>", e.g. /Campaign/totalBudget/amount).
const unitCostFieldPath = "/Campaign/unitCost/amount"

// amountErrorCodes are the documented input-error codes that are statements about a VALUE's
// size or acceptability, as opposed to permissions, state or configuration.
var amountErrorCodes = map[string]bool{
	"FIELD_VALUE_TOO_LOW":        true,
	"FIELD_VALUE_TOO_HIGH":       true,
	"CONDITIONAL_VALUE_TOO_LOW":  true,
	"CONDITIONAL_VALUE_TOO_HIGH": true,
	"INVALID_VALUE_FOR_FIELD":    true,
}

// bidAmountRefused reports whether a definite 400 is LinkedIn refusing the bid AMOUNT we sent.
// Every condition is required:
//
//   - the FULL body passes identityjson (a duplicated key would let the decoder pick one of two
//     codes) and decodes without error (a type mismatch leaves a half-read envelope);
//   - the envelope's own `status` is the HTTP status it arrived with — the identity check that
//     this body describes this response;
//   - there is at least one input error, and EVERY one names /Campaign/unitCost/amount with an
//     amount code — an envelope that also blames another field is not an amount refusal;
//   - EVERY input error echoes `input.value.decimalValue`, and it is EXACTLY the value sent
//     (compared as rationals by exactDecimal, never as float64).
//
// The message text is never consulted.
func bidAmountRefused(ae *apiError, wire string) bool {
	if len(ae.raw) == 0 || identityjson.Check(ae.raw) != nil {
		return false
	}
	var env errorEnvelope
	if err := json.Unmarshal(ae.raw, &env); err != nil {
		return false
	}
	if env.Status == nil || *env.Status != ae.StatusCode || env.ErrorDetails == nil {
		return false
	}
	all := append(append([]inputErrorWire(nil), env.ErrorDetails.InputErrors...), env.ErrorDetails.ConditionalInputErrors...)
	if len(all) == 0 {
		return false
	}
	sent, ok := exactDecimal(wire)
	if !ok {
		return false
	}
	for _, ie := range all {
		if ie.Input.InputPath.FieldPath != unitCostFieldPath || !amountErrorCodes[ie.Code] {
			return false
		}
		// The echo is REQUIRED, not merely checked when present: an input error that does not
		// say which value it refused cannot prove it was ours, so the envelope is structurally
		// incomplete and stays an ordinary definite failure, never an amount rejection.
		v := ie.Input.Value
		if v == nil || v.DecimalValue == nil {
			return false
		}
		// EXACT decimal comparison, never float64: "5.2500000000000001" parses to the same
		// float as "5.25" but is not the amount sent, so it is not proof the refusal was ours.
		echoed, ok := exactDecimal(*v.DecimalValue)
		if !ok || echoed.Cmp(sent) != 0 {
			return false
		}
	}
	return true
}

// plainDecimalRE is the only spelling an echoed amount is compared in: digits with an optional
// fraction — no sign, exponent or "a/b" ratio, which big.Rat.SetString would otherwise accept.
var plainDecimalRE = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?$`)

// exactDecimal parses a plain decimal string into an exact rational; ok is false for anything
// else. Comparing two amounts through it is exact — "5.25" and "5.250" are equal, while
// "5.2500000000000001" (the same float64 as 5.25) is not.
func exactDecimal(s string) (*big.Rat, bool) {
	if !plainDecimalRE.MatchString(s) {
		return nil, false
	}
	r, ok := new(big.Rat).SetString(s)
	return r, ok
}
