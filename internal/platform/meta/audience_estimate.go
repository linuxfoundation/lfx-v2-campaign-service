// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// The estimated audience size of the ad set a create would send (#1128), from Meta's Ad Account
// Delivery Estimate edge, GET /act_<id>/delivery_estimate
// (https://developers.facebook.com/docs/marketing-api/reference/ad-account/delivery_estimate/):
// targeting_spec and optimization_goal are required, promoted_object is "formatted as it is when
// creating an ad set", and data is a list. That page does not describe the list's fields. They are
// taken from the same estimate's ad set node
// (https://developers.facebook.com/docs/marketing-api/reference/ad-campaign-delivery-estimate/:
// estimate_mau_lower_bound, estimate_mau_upper_bound, estimate_ready) and from
// AdAccountDeliveryEstimate in Meta's Business SDK, which names the same three.
//
// Preferred over /reachestimate, whose page requires `countries` in the targeting (a create may name
// only regions) and which takes no optimization goal. Not verified against a live ad account.

// audienceEstimateFields are the only fields read; the estimate's outcome curve was removed by Meta.
const audienceEstimateFields = "estimate_mau_lower_bound,estimate_mau_upper_bound,estimate_ready"

// AudienceEstimateStatus says whether Meta gave a size.
type AudienceEstimateStatus string

const (
	// AudienceEstimateAvailable comes with both bounds.
	AudienceEstimateAvailable AudienceEstimateStatus = "available"
	// AudienceEstimateNotReady is Meta's estimate_ready false: the audience is still being filled.
	AudienceEstimateNotReady AudienceEstimateStatus = "not_ready"
	// AudienceEstimateUnavailable is a ready answer without a size: both bounds -1, or both 0. Meta
	// documents -1 on the /reachestimate page (custom audiences, some businesses; "does not mean the
	// audience is empty"). Neither value is documented for this edge.
	AudienceEstimateUnavailable AudienceEstimateStatus = "unavailable"
)

// AudienceEstimate is Meta's estimate of the people active in the past month whom the targeting
// matches. Lower and Upper are set only when Status is AudienceEstimateAvailable.
type AudienceEstimate struct {
	Status       AudienceEstimateStatus
	Lower, Upper int64
	// Countries are the whole countries counted: the create's, so ineligible and regulated ones are
	// left out, and US stands in when no place is named.
	Countries []string
}

// AudienceEstimateQuery is an estimate PrepareAudienceEstimate accepted.
type AudienceEstimateQuery struct {
	reads          targetingReads
	placements     map[string]any
	goal           string
	promotedObject map[string]any
	holdOS         bool
	callNumber     string
}

// PrepareAudienceEstimate checks the parts of in that decide the ad set's audience, optimization goal
// and promoted object, with CreateCampaign's own functions and refusals. The rest of in is not read:
// budget, dates and creatives do not change the estimate. The EU DSA disclosures are not asked for
// either; they decide whether an ad set can be published, not whom it reaches. No request is made.
func PrepareAudienceEstimate(in CampaignInput, pageID string) (*AudienceEstimateQuery, error) {
	pageID = strings.TrimSpace(pageID)
	if !numericIDRE.MatchString(pageID) {
		return nil, domain.PreflightRefusalf("the Meta connection's page id is malformed: Meta Page IDs are numeric strings")
	}
	objective := defaultObjective(strings.ToLower(strings.TrimSpace(in.Objective)))
	params, ok := objectiveParams[objective]
	if !ok {
		return nil, domain.PreflightRefusalf("unknown Meta objective: %s. Valid objectives: %s", domain.CallerValue(objective), strings.Join(objectiveKeys(), ", "))
	}
	q := &AudienceEstimateQuery{reads: targetingReads{dsaDisclosed: true}}
	r := &q.reads
	var err error
	if q.placements, err = buildPlacementTargeting(in.Placements); err != nil {
		return nil, domain.WrapPreflightRefusal(err)
	}
	customConversion, err := NormalizeCustomConversion(in)
	if err != nil {
		return nil, err
	}
	if err := CheckPlacementObjective(in.Placements, objective, in.LeadFormID); err != nil {
		return nil, err
	}
	if q.promotedObject, err = buildPromotedObject(objective, pageID, in.PixelID, customConversion); err != nil {
		return nil, domain.WrapPreflightRefusal(err)
	}
	if r.leadFormID, err = NormalizeLeadForm(objective, in.LeadFormID); err != nil {
		return nil, err
	}
	if r.leadFormID != "" {
		params, q.promotedObject = leadFormObjectiveParams, map[string]any{"page_id": pageID}
	}
	if q.callNumber, err = NormalizeCallAd(in); err != nil {
		return nil, err
	}
	if q.callNumber != "" {
		params, q.promotedObject = callObjectiveParams, map[string]any{"page_id": pageID}
		callPlacementTargeting(q.placements)
	}
	app, err := NormalizeMessageAd(in)
	if err != nil {
		return nil, err
	}
	if app != "" {
		params = messageObjectiveParams
	}
	event, err := NormalizeConversionEvent(objective, in.ConversionEvent)
	if err != nil {
		return nil, err
	}
	if err := CheckWebsiteLeads(objective, event, in.PixelID, in.LeadFormID); err != nil {
		return nil, err
	}
	if IsWebsiteLeads(objective, event, customConversion) {
		params, q.promotedObject = websiteLeadObjectiveParams, websiteLeadPromotedObject(in.PixelID, event, customConversion)
	} else if event != "" && q.promotedObject != nil {
		q.promotedObject["custom_event_type"] = event
	}
	if r.audience, err = NormalizeAudienceTargeting(in.Targeting); err != nil {
		return nil, err
	}
	if err := CheckDevicePlacements(r.audience, in.Placements); err != nil {
		return nil, err
	}
	if err := CheckUserOS(r.audience, objective); err != nil {
		return nil, err
	}
	if r.adCategories, r.adCategoryCountries, err = NormalizeSpecialAdCategories(in.SpecialAdCategories, in.SpecialAdCategoryCountries); err != nil {
		return nil, err
	}
	if len(r.adCategories) > 0 {
		if err := CheckSpecialAdCategoryTargeting(r.audience); err != nil {
			return nil, err
		}
	}
	q.holdOS = holdsUserOS(objective, r.adCategories)
	if r.brandSafety, err = NormalizeBrandSafety(in.BrandSafety); err != nil {
		return nil, err
	}
	q.goal = params.OptimizationGoal
	if g, err := NormalizeOptimizationGoal(objective, in.LeadFormID, app, in.OptimizationGoal); err != nil {
		return nil, err
	} else if err := CheckValueGoal(g, event, customConversion); err != nil {
		return nil, err
	} else if g != "" {
		q.goal = g
		q.promotedObject = goalPromotedObject(objective, g, pageID, q.promotedObject)
	}
	if r.geoCountries, _, _, err = resolveGeoCountries(in.GeoTargets, r.audience); err != nil {
		return nil, err
	}
	if err := CheckCallTargets(q.callNumber, in.GeoTargets, r.audience); err != nil {
		return nil, err
	}
	if q.callNumber != "" {
		r.audience = callTargeting(r.audience)
	}
	return q, nil
}

// EstimateAudience runs the create's validation reads for q, then one GET for the estimate on the
// client's ad account. The client must be built with the connection's Page, which a lead form is
// checked against. A refusal is a domain.PreflightRefusal, as at create.
func (c *Client) EstimateAudience(ctx context.Context, q *AudienceEstimateQuery) (*AudienceEstimate, error) {
	accountID := c.account.AccountID
	if err := ValidateAccountID(accountID); err != nil {
		return nil, err
	}
	geoParents, _, err := c.checkTargetingReads(ctx, accountID, q.reads)
	if err != nil {
		return nil, err
	}
	if err := checkCallCountry(q.callNumber, slices.Concat(q.reads.geoCountries, geoParents)); err != nil {
		return nil, err
	}
	params := url.Values{"fields": {audienceEstimateFields}, "optimization_goal": {q.goal}}
	spec, err := json.Marshal(adSetTargeting(q.reads.geoCountries, q.reads.audience, q.placements, q.reads.brandSafety, q.holdOS))
	if err != nil {
		return nil, fmt.Errorf("meta audience estimate: encode the targeting: %w", err)
	}
	params.Set("targeting_spec", string(spec))
	if q.promotedObject != nil {
		obj, err := json.Marshal(q.promotedObject)
		if err != nil {
			return nil, fmt.Errorf("meta audience estimate: encode the promoted object: %w", err)
		}
		params.Set("promoted_object", string(obj))
	}
	path := "/" + accountID + "/delivery_estimate"
	raw, err := c.getChecked(ctx, path+"?"+params.Encode())
	if err != nil {
		return nil, scrubAudienceEstimateError(err)
	}
	est, err := decodeAudienceEstimate(raw)
	if err != nil {
		return nil, fmt.Errorf("read meta audience estimate: %w", &transportError{Method: http.MethodGet, Path: path, Err: err})
	}
	est.Countries = q.reads.geoCountries
	return est, nil
}

// audienceEstimateError is a failed estimate request. Its message never carries the query, which is the
// whole targeting, custom audience ids included; Unwrap keeps the chain, so a caller classifies it as
// before.
type audienceEstimateError struct {
	msg string
	err error
}

func (e *audienceEstimateError) Error() string { return "read meta audience estimate: " + e.msg }
func (e *audienceEstimateError) Unwrap() error { return e.err }

// scrubAudienceEstimateError wraps err. Meta's own answer, or a failure after sending, keeps its
// diagnostics without the query. Any other error (a connection never made, say) may already have the
// path in its text, where it cannot be cut, so only a fixed sentence stands for it.
func scrubAudienceEstimateError(err error) error {
	cutErrorQueries(err)
	msg := "the request could not be sent"
	var ae *APIError
	var te *transportError
	switch {
	case errors.As(err, &ae):
		msg = ae.Error()
	case errors.As(err, &te):
		msg = te.Error()
	}
	return &audienceEstimateError{msg: msg, err: err}
}

// decodeAudienceEstimate reads the one estimate of a 2xx body. Anything that is not a clear size, a
// clear "not ready" or a clear "no size" is an error. Errors do not echo a value.
func decodeAudienceEstimate(raw json.RawMessage) (*AudienceEstimate, error) {
	var page struct {
		Data []struct {
			Ready *bool  `json:"estimate_ready"`
			Lower *int64 `json:"estimate_mau_lower_bound"`
			Upper *int64 `json:"estimate_mau_upper_bound"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &page); err != nil {
		return nil, errors.New("the estimate is not of the expected shape")
	}
	if len(page.Data) != 1 {
		return nil, fmt.Errorf("expected one estimate, got %d", len(page.Data))
	}
	e := page.Data[0]
	switch {
	case e.Ready == nil:
		return nil, errors.New("estimate_ready is missing")
	case !*e.Ready:
		return &AudienceEstimate{Status: AudienceEstimateNotReady}, nil
	case e.Lower == nil || e.Upper == nil:
		return nil, errors.New("a ready estimate has no lower or no upper bound")
	case *e.Lower == *e.Upper && (*e.Lower == -1 || *e.Lower == 0):
		return &AudienceEstimate{Status: AudienceEstimateUnavailable}, nil
	case *e.Lower < 0 || *e.Upper < *e.Lower:
		return nil, errors.New("the estimate's bounds are negative or out of order")
	}
	return &AudienceEstimate{Status: AudienceEstimateAvailable, Lower: *e.Lower, Upper: *e.Upper}, nil
}
