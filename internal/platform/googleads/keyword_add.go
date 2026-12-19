// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"unicode/utf8"
)

// ---------------------------------------------------------------------------
// Positive keyword add on a LIVE Search ad group (G28, #926).
//
// The create path attaches a Search ad group's positive keywords in its one adGroupCriteria:mutate
// (createAdGroupTargeting). This file is the edit-path counterpart: it reads the keywords an ad
// group already holds, so a repeat is reported ALREADY_PRESENT instead of being sent, and it
// creates ONE keyword criterion per mutate, so every keyword gets its own outcome.
//
// One mutate per keyword rather than one batch with partialFailure: this client never sets
// partialFailure (its partial-failure response shape has not been exercised here), and an atomic
// batch would let one refused keyword take every acceptable one down with it. A one-operation
// mutate is the create path's request with one keyword, so the request and acknowledgement shapes
// are the ones the create path already relies on.
// ---------------------------------------------------------------------------

// MaxKeywordAdditions bounds one add request: at most this many distinct keywords, each its own
// mutate inside the orchestrator's mutation timeout. The same bound as the X and Reddit add.
const MaxKeywordAdditions = 20

// keywordAdditionTextRE is the character rule for a keyword added to a live ad group: letters,
// combining marks, digits, spaces and & ' . - only. It is the rule the add-negative-keywords
// endpoint pins on Google keyword text (design/brief.go NegativeKeywordInput), so a keyword the
// edit path accepts as an exclusion and one it accepts as a target are spelled the same way, and
// symbols Google refuses in keyword text (! @ % , * ; < > and the like) are refused here before
// anything is sent rather than coming back as a REJECTED keyword.
var keywordAdditionTextRE = regexp.MustCompile(`^[\p{L}\p{M}\p{N} &'.\-]+$`)

// ValidateKeywordAdditions applies the create path's positive-keyword rules (validateKeywordList:
// trimmed, 1-80 characters, match type EXACT/PHRASE/BROAD, an optional CPC bid in the create
// path's range, a case-insensitive duplicate dropped and one naming a different bid refused) plus
// the character rule above, internal whitespace runs collapsed first, and 1..MaxKeywordAdditions
// distinct keywords. Pure, so the service can answer 400 before anything is contacted and the
// dispatcher re-applies the same rules. The match type is returned upper-cased.
func ValidateKeywordAdditions(keywords []Keyword) ([]Keyword, error) {
	if len(keywords) == 0 {
		return nil, fmt.Errorf("google-ads: send 1 to %d keywords, got 0", MaxKeywordAdditions)
	}
	collapsed := make([]Keyword, len(keywords))
	for i, kw := range keywords {
		kw.Text = strings.Join(strings.Fields(kw.Text), " ")
		if kw.Text != "" && !keywordAdditionTextRE.MatchString(kw.Text) {
			return nil, fmt.Errorf("google-ads: keyword %d may hold only letters, digits, spaces and & ' . -", i)
		}
		collapsed[i] = kw
	}
	// The create path's cap is 60 per ad group create; the add's own, smaller cap is applied to
	// the DISTINCT list below, so the generous one here only bounds the work.
	out, err := validateKeywordList("keyword", collapsed, maxKeywords, true)
	if err != nil {
		return nil, err
	}
	if len(out) > MaxKeywordAdditions {
		return nil, fmt.Errorf("google-ads: send 1 to %d distinct keywords, got %d", MaxKeywordAdditions, len(out))
	}
	return out, nil
}

// AdGroupKeyword is one positive keyword criterion a live ad group holds.
type AdGroupKeyword struct {
	CriterionID string
	Text        string
	MatchType   string
	Status      string
}

// gaqlAdGroupKeywordRow is one googleAds:search row for the ad-group keyword read. criterionId and
// the ids are int64 upstream, so strings on the wire; negative is a proto bool omitted when false.
type gaqlAdGroupKeywordRow struct {
	Campaign struct {
		ID string `json:"id"`
	} `json:"campaign"`
	AdGroup struct {
		ID string `json:"id"`
	} `json:"adGroup"`
	AdGroupCriterion struct {
		CriterionID string `json:"criterionId"`
		Negative    bool   `json:"negative"`
		Type        string `json:"type"`
		Status      string `json:"status"`
		Keyword     struct {
			Text      string `json:"text"`
			MatchType string `json:"matchType"`
		} `json:"keyword"`
	} `json:"adGroupCriterion"`
}

// ListAdGroupKeywords returns the live POSITIVE keyword criteria of one ad group of one campaign.
//
// It exists for the add path's already-present check: Google refuses a second criterion with the
// same text and match type in an ad group, so a keyword already there is reported, not resent.
// GAQL drops REMOVED criteria by default, so the result is what would collide. Every WHERE filter
// is re-applied to each row (another campaign's or ad group's row, a negative, a non-keyword
// criterion or an unknown match type refuses the whole read), because a row trusted by mistake
// would suppress a keyword the caller asked to add. Zero rows is (nil, nil): the ad group holds
// no positive keyword, or does not exist — the dispatcher establishes the ad group is this
// campaign's from the campaign row, not from this read.
func (c *Client) ListAdGroupKeywords(ctx context.Context, campaignID, adGroupID string) ([]AdGroupKeyword, error) {
	if err := c.validateAccountIDs(); err != nil {
		return nil, err
	}
	if err := ValidateCampaignID(campaignID); err != nil {
		return nil, err
	}
	if canonicalCampaignID(adGroupID) == "" {
		return nil, fmt.Errorf("google-ads: ad group id %q is not the canonical base-10 spelling of a positive int64", adGroupID)
	}
	query := "SELECT campaign.id, ad_group.id, ad_group_criterion.criterion_id, ad_group_criterion.negative, " +
		"ad_group_criterion.type, ad_group_criterion.status, ad_group_criterion.keyword.text, ad_group_criterion.keyword.match_type " +
		"FROM ad_group_criterion WHERE campaign.id = " + campaignID + " AND ad_group.id = " + adGroupID +
		" AND ad_group_criterion.type = 'KEYWORD' AND ad_group_criterion.negative = FALSE"
	rows, err := c.gaqlSearch(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("google-ads: list keywords of ad group %s: %w", adGroupID, err)
	}
	out := make([]AdGroupKeyword, 0, len(rows))
	for i, raw := range rows {
		var row gaqlAdGroupKeywordRow
		if uErr := json.Unmarshal(raw, &row); uErr != nil {
			return nil, &transportError{Method: http.MethodPost, Path: c.customerPath("googleAds:search"),
				Err: fmt.Errorf("decode ad group keyword row at index %d: %w", i, uErr)}
		}
		crit := row.AdGroupCriterion
		switch {
		case row.Campaign.ID != campaignID || row.AdGroup.ID != adGroupID:
			return nil, fmt.Errorf("google-ads: ad group %s keyword row %d reports campaign %q ad group %q; refusing to trust this response", adGroupID, i, row.Campaign.ID, row.AdGroup.ID)
		case crit.Negative || crit.Type != criterionTypeKeyword:
			return nil, fmt.Errorf("google-ads: ad group %s keyword row %d is not a positive keyword criterion (negative=%t type=%q); refusing to trust this response", adGroupID, i, crit.Negative, crit.Type)
		case !numericID(crit.CriterionID):
			return nil, fmt.Errorf("google-ads: ad group %s keyword row %d carries a criterion id that is not an integer; refusing to trust this response", adGroupID, i)
		case !utf8.ValidString(crit.Keyword.Text) || strings.TrimSpace(crit.Keyword.Text) == "":
			return nil, fmt.Errorf("google-ads: ad group %s keyword row %d carries no usable keyword text; refusing to trust this response", adGroupID, i)
		}
		switch crit.Keyword.MatchType {
		case MatchTypeExact, MatchTypePhrase, MatchTypeBroad:
		default:
			return nil, fmt.Errorf("google-ads: ad group %s keyword row %d reports the match type %q; refusing to trust this response", adGroupID, i, crit.Keyword.MatchType)
		}
		// Only ENABLED or PAUSED is a status the add acts on: the dispatcher reads anything but
		// ENABLED as paused, so an omitted or unknown status would be reported as a definite
		// FAILED/PAUSED with no proof. REMOVED never matches this query's live criteria either.
		switch crit.Status {
		case StatusEnabled, StatusPaused:
		default:
			return nil, fmt.Errorf("google-ads: ad group %s keyword row %d reports the status %q; refusing to trust this response", adGroupID, i, crit.Status)
		}
		out = append(out, AdGroupKeyword{CriterionID: crit.CriterionID, Text: crit.Keyword.Text, MatchType: crit.Keyword.MatchType, Status: crit.Status})
	}
	return out, nil
}

// AddAdGroupKeyword creates ONE positive keyword criterion, ENABLED, in an existing ad group — the
// create path's keyword operation (createAdGroupTargeting) on its own — and returns its criterion
// id. kw must have come through ValidateKeywordAdditions; it is re-validated here, at the package
// boundary, so a keyword the create path would refuse cannot be added by editing.
//
// Sent once, non-idempotent (no retry after a 429: adGroupCriteria:mutate has no idempotency key).
// Outcomes: an error marked NotAttempted (nothing left this process), an error IsOutcomeUnconfirmed
// reports (the criterion may exist), or a plain error — Google's definite refusal.
func (c *Client) AddAdGroupKeyword(ctx context.Context, adGroupID string, kw Keyword) (string, error) {
	if err := c.validateAccountIDs(); err != nil {
		return "", &notAttemptedError{err: err}
	}
	if canonicalCampaignID(adGroupID) == "" {
		return "", &notAttemptedError{err: fmt.Errorf("google-ads: ad group id %q is not the canonical base-10 spelling of a positive int64", adGroupID)}
	}
	validated, err := ValidateKeywordAdditions([]Keyword{kw})
	if err != nil {
		return "", &notAttemptedError{err: err}
	}
	k := validated[0]
	if ctxErr := ctx.Err(); ctxErr != nil {
		return "", &notAttemptedError{err: fmt.Errorf("google-ads keyword add aborted before any request (ad group %s; context already done): %w", adGroupID, ctxErr)}
	}
	op := mutateOperation{Create: adGroupCriterionCreate{
		AdGroup:      "customers/" + c.account.CustomerID + "/adGroups/" + adGroupID,
		Status:       StatusEnabled,
		CpcBidMicros: k.cpcBidMicros,
		Keyword:      &keywordInfo{Text: k.Text, MatchType: k.MatchType},
	}}
	resp, err := c.doRequest(ctx, http.MethodPost, c.customerPath("adGroupCriteria:mutate"), mutateRequest{Operations: []mutateOperation{op}}, false)
	if err != nil {
		if ProbeNotSent(err) || RequestNotTransmitted(err) {
			return "", &notAttemptedError{err: fmt.Errorf("google-ads keyword add was not sent (ad group %s): %w", adGroupID, err)}
		}
		if createOutcomeAmbiguous(err) {
			return "", &unconfirmedKeywordError{msg: fmt.Sprintf("google-ads keyword add UNCONFIRMED (ad group %s; the keyword may exist — read the ad group's keywords before retrying)", adGroupID), err: err}
		}
		return "", fmt.Errorf("google-ads keyword add refused (ad group %s; the keyword was not added): %w", adGroupID, err)
	}
	// A repeated key (results, resourceName, or a case-folded twin) lets Unmarshal keep whichever
	// value comes last, so an acknowledgement naming this ad group could be picked out of a
	// contradictory body. That is not a confirmation (hasDuplicateKeys, campaign_lookup.go).
	if hasDuplicateKeys(resp) {
		return "", &unconfirmedKeywordError{msg: fmt.Sprintf("google-ads keyword add UNCONFIRMED (ad group %s; 2xx with a mutate response that repeats a key)", adGroupID)}
	}
	var mr mutateResponse
	if uErr := json.Unmarshal(resp, &mr); uErr != nil || len(mr.Results) != 1 {
		return "", &unconfirmedKeywordError{msg: fmt.Sprintf("google-ads keyword add UNCONFIRMED (ad group %s; 2xx with a malformed mutate response)", adGroupID)}
	}
	gotAdGroup, critID := c.adGroupCriterionID(mr.Results[0].ResourceName)
	if gotAdGroup != adGroupID || critID == "" {
		return "", &unconfirmedKeywordError{msg: fmt.Sprintf("google-ads keyword add UNCONFIRMED (ad group %s; the acknowledgement names criterion %q)", adGroupID, mr.Results[0].ResourceName)}
	}
	return critID, nil
}
