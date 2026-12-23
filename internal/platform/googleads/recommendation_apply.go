// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"
)

// ---------------------------------------------------------------------------
// Apply or dismiss one recommendation (#1098, C30 part 2, gap G35). This changes a live campaign,
// so the dispatcher gates it, proves ownership and re-reads after it; this file only reads one
// recommendation, sends one RecommendationService call, and checks Google's answer names the
// recommendation that was addressed.
//
// Built to Google's documented v26 shape and not yet run against a live account (the probe on
// #1098 is pending):
//
//	POST customers/{id}/recommendations:apply
//	  {"operations":[{"resourceName":"customers/{id}/recommendations/{r}",
//	                  "keyword":{"adGroup":"customers/{id}/adGroups/{g}","matchType":"PHRASE"}}]}
//	POST customers/{id}/recommendations:dismiss
//	  {"operations":[{"resourceName":"customers/{id}/recommendations/{r}"}]}
//
// Each answers {"results":[{"resourceName":...}]}. One operation and no partialFailure, so the
// call is atomic: a refusal changed nothing.
// ---------------------------------------------------------------------------

// RecommendationTypeKeyword is the one RecommendationType this service applies: adding the
// recommended keyword to the ad group Google names, which the keyword add (G28) already does.
const RecommendationTypeKeyword = "KEYWORD"

// ErrRecommendationRefused reports a definite refusal of an apply or dismiss by Google (a 400
// that is not a concurrent-modification retry): nothing was changed.
var ErrRecommendationRefused = errors.New("google ads refused the recommendation change")

// ErrRecommendationOutOfScope reports that the recommendation read by its resource name is
// another campaign's, or the account's with no campaign: a caller error, not a fault to retry.
var ErrRecommendationOutOfScope = errors.New("the recommendation is not this campaign's")

// KeywordBidIsInert reports whether a keyword's own CPC bid goes unused under this
// campaign.bidding_strategy_type: true only for the automated strategies this client names, under
// which Google stores a criterion's cpc_bid_micros and never bids it (bidding.go). Under MANUAL_CPC,
// or a type this client does not know, a bid the recommendation carries could be the keyword's
// bid, so a KEYWORD recommendation is not applied there until a probe shows what an apply without
// cpcBidMicros sets (#1098).
func KeywordBidIsInert(biddingStrategyType string) bool {
	switch biddingStrategyType {
	case googleBiddingTargetSpend, googleBiddingMaximizeConversions, googleBiddingTargetCPA,
		googleBiddingMaximizeConversionValue, googleBiddingTargetROAS:
		return true
	default:
		return false
	}
}

// RecommendationDetail is one recommendation read by its resource name, with what applying a
// KEYWORD recommendation needs. AdGroupID is "" when the recommendation names no ad group.
type RecommendationDetail struct {
	ResourceName     string
	Type             string
	Dismissed        bool
	AdGroupID        string
	KeywordText      string
	KeywordMatchType string
}

// gaqlRecommendationDetailRow is one row of GetRecommendation.
type gaqlRecommendationDetailRow struct {
	Recommendation struct {
		ResourceName          string `json:"resourceName"`
		Type                  string `json:"type"`
		Campaign              string `json:"campaign"`
		AdGroup               string `json:"adGroup"`
		Dismissed             bool   `json:"dismissed"`
		KeywordRecommendation *struct {
			Keyword struct {
				Text      string `json:"text"`
				MatchType string `json:"matchType"`
			} `json:"keyword"`
		} `json:"keywordRecommendation"`
	} `json:"recommendation"`
}

// GetRecommendation reads ONE recommendation by its resource name, and proves it is this
// customer's and names campaignID:
//
//   - found, on this campaign -> (detail, nil)
//   - Google returns no row    -> (nil, nil) — gone, applied or expired
//   - anything unverifiable    -> (nil, error)
func (c *Client) GetRecommendation(ctx context.Context, campaignID, resourceName string) (*RecommendationDetail, error) {
	const op = "recommendation"
	if err := c.validateAccountIDs(); err != nil {
		return nil, err
	}
	_, inScope, err := campaignScopePredicate([]string{campaignID}, "get "+op)
	if err != nil {
		return nil, err
	}
	// Validated before interpolation: the name holds no quote, backslash, slash or space.
	if err := c.ValidateRecommendationResourceName(resourceName); err != nil {
		return nil, err
	}
	rows, err := c.gaqlSearch(ctx, "SELECT recommendation.resource_name, recommendation.type, recommendation.campaign, "+
		"recommendation.ad_group, recommendation.dismissed, recommendation.keyword_recommendation FROM recommendation "+
		"WHERE recommendation.resource_name = '"+resourceName+"'")
	if err != nil {
		return nil, fmt.Errorf("google-ads %s: %w", op, err)
	}
	if len(rows) == 0 {
		return nil, nil
	}
	if len(rows) > 1 {
		return nil, fmt.Errorf("google-ads %s: expected at most 1 row, got %d; refusing to trust this response", op, len(rows))
	}
	var row gaqlRecommendationDetailRow
	if err := c.decodeGuardedRow(rows[0], 0, op, "recommendation", &row); err != nil {
		return nil, err
	}
	rec := row.Recommendation
	if rec.ResourceName != resourceName {
		return nil, fmt.Errorf("google-ads %s: the row names %q, not the recommendation asked for; refusing to trust this response", op, capForError(rec.ResourceName))
	}
	// A recommendation of another campaign is never acted on through this one.
	if err := assertCampaignInScope(c.campaignIDFromResourceName(rec.Campaign), inScope, "get "+op); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrRecommendationOutOfScope, err)
	}
	out := &RecommendationDetail{ResourceName: rec.ResourceName, Type: strings.TrimSpace(rec.Type), Dismissed: rec.Dismissed}
	if out.Type == "" {
		out.Type = "UNSPECIFIED"
	}
	if len(out.Type) > maxRecommendationTypeLen {
		return nil, fmt.Errorf("google-ads %s: a recommendation type longer than %d bytes; refusing to trust this response", op, maxRecommendationTypeLen)
	}
	if rec.AdGroup != "" {
		if out.AdGroupID = c.adGroupIDFromResourceName(rec.AdGroup); out.AdGroupID == "" {
			return nil, fmt.Errorf("google-ads %s: ad group %q is not one of this customer's; refusing to trust this response", op, capForError(rec.AdGroup))
		}
	}
	if kr := rec.KeywordRecommendation; kr != nil {
		out.KeywordText, out.KeywordMatchType = kr.Keyword.Text, strings.TrimSpace(kr.Keyword.MatchType)
	}
	return out, nil
}

// adGroupIDFromResourceName is campaignIDFromResourceName for customers/{this}/adGroups/{id}.
func (c *Client) adGroupIDFromResourceName(resourceName string) string {
	parts := strings.Split(resourceName, "/")
	if len(parts) != 4 || parts[0] != "customers" || parts[1] != c.account.CustomerID || parts[2] != "adGroups" {
		return ""
	}
	return canonicalCampaignID(parts[3])
}

// recommendationKeywordParameters is ApplyRecommendationOperation.KeywordParameters. cpc_bid_micros
// is deliberately absent: Google then uses the ad group's bid under its bidding strategy, so
// applying never sets a bid this service did not choose.
type recommendationKeywordParameters struct {
	AdGroup   string `json:"adGroup"`
	MatchType string `json:"matchType"`
}

// recommendationOperation is one apply or dismiss operation.
type recommendationOperation struct {
	ResourceName string                           `json:"resourceName"`
	Keyword      *recommendationKeywordParameters `json:"keyword,omitempty"`
}

type recommendationRequest struct {
	Operations []recommendationOperation `json:"operations"`
}

// ApplyKeywordRecommendation applies one KEYWORD recommendation: the keyword goes to adGroupID
// with matchType, and no bid. Sent once (never retried). The caller must have proven, from
// GetRecommendation and its own records, that the recommendation is this campaign's KEYWORD one
// and the ad group is the campaign's.
func (c *Client) ApplyKeywordRecommendation(ctx context.Context, campaignID, resourceName, adGroupID, matchType string) error {
	if err := c.validateAccountIDs(); err != nil {
		return &notAttemptedNegativeKeywordError{err: err}
	}
	if err := c.ValidateRecommendationResourceName(resourceName); err != nil {
		return &notAttemptedNegativeKeywordError{err: err}
	}
	if canonicalCampaignID(adGroupID) == "" {
		return &notAttemptedNegativeKeywordError{err: fmt.Errorf("google-ads: ad group id %q is not the canonical base-10 spelling of a positive int64", capForError(adGroupID))}
	}
	switch matchType {
	case MatchTypeExact, MatchTypePhrase, MatchTypeBroad:
	default:
		return &notAttemptedNegativeKeywordError{err: fmt.Errorf("google-ads: match type %q is not EXACT, PHRASE or BROAD", capForError(matchType))}
	}
	op := recommendationOperation{ResourceName: resourceName, Keyword: &recommendationKeywordParameters{
		AdGroup: "customers/" + c.account.CustomerID + "/adGroups/" + adGroupID, MatchType: matchType,
	}}
	return c.sendRecommendationChange(ctx, "recommendations:apply", "recommendation apply", campaignID, op)
}

// DismissRecommendation dismisses one recommendation. Sent once (never retried). Dismissing
// changes nothing that serves; the caller still proves it is this campaign's first.
func (c *Client) DismissRecommendation(ctx context.Context, campaignID, resourceName string) error {
	if err := c.validateAccountIDs(); err != nil {
		return &notAttemptedNegativeKeywordError{err: err}
	}
	if err := c.ValidateRecommendationResourceName(resourceName); err != nil {
		return &notAttemptedNegativeKeywordError{err: err}
	}
	return c.sendRecommendationChange(ctx, "recommendations:dismiss", "recommendation dismiss", campaignID, recommendationOperation{ResourceName: resourceName})
}

// sendRecommendationChange is sendNegativeEdit for the RecommendationService: one operation, sent
// once, with the same outcome contract. Not sent -> NotAttempted; an ambiguous transport outcome,
// or a 2xx that does not name exactly the addressed recommendation -> Unconfirmed; a definite 400
// -> ErrRecommendationRefused; anything else is a definite failure (the call is atomic).
func (c *Client) sendRecommendationChange(ctx context.Context, endpoint, what, campaignID string, op recommendationOperation) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return &notAttemptedNegativeKeywordError{err: fmt.Errorf("google-ads %s aborted before any request (context already done; campaign %s unchanged): %w", what, campaignID, ctxErr)}
	}
	resp, err := c.doRequest(ctx, http.MethodPost, c.customerPath(endpoint), recommendationRequest{Operations: []recommendationOperation{op}}, false)
	if err != nil {
		switch {
		case ProbeNotSent(err) || RequestNotTransmitted(err):
			return &notAttemptedNegativeKeywordError{err: fmt.Errorf("google-ads %s was not sent (campaign %s unchanged): %w", what, campaignID, err)}
		case createOutcomeAmbiguous(err):
			return &unconfirmedNegativeKeywordError{err: fmt.Errorf("google-ads %s UNCONFIRMED (campaign %s; it may have been applied — read the campaign before retrying): %w", what, campaignID, err)}
		}
		var ae *apiError
		if errors.As(err, &ae) && ae.StatusCode == http.StatusBadRequest && !onlyConcurrentModification(ae.ErrorCodes) {
			return fmt.Errorf("google-ads %s refused (campaign %s; nothing changed): %w: %w", what, campaignID, ErrRecommendationRefused, err)
		}
		return fmt.Errorf("google-ads %s failed (campaign %s; the call is atomic, so nothing changed): %w", what, campaignID, err)
	}
	if !utf8.Valid(resp) || hasUnpairedSurrogateEscape(resp) || hasDuplicateKeys(resp) {
		return &unconfirmedNegativeKeywordError{err: fmt.Errorf("google-ads %s UNCONFIRMED (campaign %s; 2xx with an ambiguous response)", what, campaignID)}
	}
	var mr mutateResponse
	if uErr := json.Unmarshal(resp, &mr); uErr != nil || len(mr.Results) != 1 || mr.Results[0].ResourceName != op.ResourceName {
		return &unconfirmedNegativeKeywordError{err: fmt.Errorf("google-ads %s UNCONFIRMED (campaign %s; 2xx whose result does not name the recommendation addressed)", what, campaignID)}
	}
	return nil
}
