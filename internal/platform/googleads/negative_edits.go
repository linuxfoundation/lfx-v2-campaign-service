// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"
)

// Negative keyword edits on a live campaign (G29, #955): the read of the shared negative keyword
// lists attached to a campaign, the removal of campaign-level negative keyword criteria, and the
// attach / detach of shared negative keyword lists. The read of the campaign's negative keyword
// criteria is ListCampaignNegativeKeywords (negative_keywords.go).

// CampaignSharedNegativeList is one shared negative keyword list attached to a campaign.
type CampaignSharedNegativeList struct {
	// ResourceName is customers/<cid>/sharedSets/<id> on this client's account. ID is its <id>.
	ResourceName string
	ID           string
	Name         string
}

// gaqlCampaignSharedSetRow is one googleAds:search row of the attached-lists query.
type gaqlCampaignSharedSetRow struct {
	Campaign struct {
		ID string `json:"id"`
	} `json:"campaign"`
	CampaignSharedSet struct {
		Status string `json:"status"`
	} `json:"campaignSharedSet"`
	SharedSet struct {
		ID           string `json:"id"`
		ResourceName string `json:"resourceName"`
		Name         string `json:"name"`
		Type         string `json:"type"`
	} `json:"sharedSet"`
}

// ListCampaignSharedNegativeKeywordLists returns the NEGATIVE_KEYWORDS shared sets attached to one
// campaign (campaign_shared_set rows that are ENABLED). A campaign with none, or no such campaign,
// is (nil, nil), as for ListCampaignNegativeKeywords. Every row must name this campaign, an
// ENABLED link, a NEGATIVE_KEYWORDS set and a canonical shared set of this account, or the whole
// read fails: a row that cannot be trusted would let a detach address a list that is not this
// campaign's.
func (c *Client) ListCampaignSharedNegativeKeywordLists(ctx context.Context, campaignID string) ([]CampaignSharedNegativeList, error) {
	if err := c.validateAccountIDs(); err != nil {
		return nil, err
	}
	// Validated before interpolation into the GAQL text.
	if err := ValidateCampaignID(campaignID); err != nil {
		return nil, err
	}
	query := "SELECT campaign.id, campaign_shared_set.status, shared_set.id, shared_set.resource_name, " +
		"shared_set.name, shared_set.type FROM campaign_shared_set WHERE campaign.id = " + campaignID +
		" AND shared_set.type = 'NEGATIVE_KEYWORDS' AND campaign_shared_set.status = 'ENABLED'"
	rows, err := c.gaqlSearch(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("google-ads: list shared negative keyword lists of campaign %s: %w", campaignID, err)
	}
	prefix := "customers/" + c.account.CustomerID + "/sharedSets/"
	out := make([]CampaignSharedNegativeList, 0, len(rows))
	seen := make(map[string]bool, len(rows))
	for i, raw := range rows {
		var row gaqlCampaignSharedSetRow
		if uErr := json.Unmarshal(raw, &row); uErr != nil {
			return nil, &transportError{
				Method: http.MethodPost,
				Path:   c.customerPath("googleAds:search"),
				Err:    fmt.Errorf("decode campaign shared set row at index %d: %w", i, uErr),
			}
		}
		s := row.SharedSet
		switch {
		case row.Campaign.ID != campaignID:
			return nil, fmt.Errorf("google-ads: campaign %s shared set row at index %d reports a different campaign; refusing to trust this response", campaignID, i)
		case row.CampaignSharedSet.Status != sharedSetStatusEnabled || s.Type != sharedSetTypeNegativeKeywords:
			return nil, fmt.Errorf("google-ads: campaign %s shared set row at index %d is not an ENABLED link to a %s set; refusing to trust this response", campaignID, i, sharedSetTypeNegativeKeywords)
		case canonicalCampaignID(s.ID) == "" || s.ResourceName != prefix+s.ID:
			return nil, fmt.Errorf("google-ads: campaign %s shared set row at index %d is not a shared set of account %s with a canonical id; refusing to trust this response", campaignID, i, c.account.CustomerID)
		case seen[s.ID]:
			return nil, fmt.Errorf("google-ads: campaign %s shared set row at index %d repeats shared set %s; refusing to trust this response", campaignID, i, s.ID)
		}
		seen[s.ID] = true
		out = append(out, CampaignSharedNegativeList{ResourceName: s.ResourceName, ID: s.ID, Name: s.Name})
	}
	return out, nil
}

// negativeEditOperation is one :mutate operation that is either a create or a remove. The shared
// mutateOperation carries no remove, and keywordMutateOperation is the ad group criterion's.
type negativeEditOperation struct {
	Create any    `json:"create,omitempty"`
	Remove string `json:"remove,omitempty"`
	// Update and UpdateMask carry an UPDATE operation (the ad schedule change's bid modifier,
	// #1079). Both are omitted on a create or a remove, so those payloads are unchanged.
	Update     any    `json:"update,omitempty"`
	UpdateMask string `json:"updateMask,omitempty"`
}

// negativeEditRequest is the :mutate body. partialFailure is not set, so the batch is atomic.
type negativeEditRequest struct {
	Operations []negativeEditOperation `json:"operations"`
}

// RemoveCampaignNegativeKeywords removes negative keyword criteria from a campaign in ONE atomic
// campaignCriteria:mutate, sent once (non-idempotent: never retried on a 429). The caller must
// have proven each id is a negative keyword criterion of this campaign
// (ListCampaignNegativeKeywords): this method only checks their shape.
//
// Errors follow AddCampaignNegativeKeywords: NotAttempted when nothing was sent, Unconfirmed when
// the criteria may have been removed (an ambiguous failure, or a 2xx that does not name each
// removed criterion at its index), and a plain error when Google refused the batch, so none was
// removed.
func (c *Client) RemoveCampaignNegativeKeywords(ctx context.Context, campaignID string, criterionIDs []string) error {
	if err := c.validateAccountIDs(); err != nil {
		return &notAttemptedNegativeKeywordError{err: err}
	}
	if err := ValidateCampaignID(campaignID); err != nil {
		return &notAttemptedNegativeKeywordError{err: err}
	}
	if len(criterionIDs) == 0 {
		return nil
	}
	names := make([]string, len(criterionIDs))
	ops := make([]negativeEditOperation, len(criterionIDs))
	for i, id := range criterionIDs {
		if !numericID(id) {
			return &notAttemptedNegativeKeywordError{err: fmt.Errorf("google-ads: criterion id %q is not the base-10 spelling of an integer", capForError(id))}
		}
		names[i] = "customers/" + c.account.CustomerID + "/campaignCriteria/" + campaignID + "~" + id
		ops[i] = negativeEditOperation{Remove: names[i]}
	}
	return c.sendNegativeEdit(ctx, "campaignCriteria:mutate", "negative keyword removal", campaignID, ops,
		func(i int, resourceName string) bool { return resourceName == names[i] })
}

// ValidateSharedNegativeKeywordListNames checks shared set resource names as the create path does
// (validateSharedNegativeKeywordLists: customers/<this account>/sharedSets/<canonical id>, at most
// 20 distinct) and returns them trimmed and de-duplicated.
func (c *Client) ValidateSharedNegativeKeywordListNames(lists []string) ([]string, error) {
	return validateSharedNegativeKeywordLists(campaignKindSearch, c.account.CustomerID, lists)
}

// CheckSharedNegativeKeywordLists refuses, with a read and before any write, a list that is not an
// ENABLED NEGATIVE_KEYWORDS shared set of this account (checkSharedNegativeKeywordListTypes, the
// create path's check). lists must be ValidateSharedNegativeKeywordListNames' output.
func (c *Client) CheckSharedNegativeKeywordLists(ctx context.Context, lists []string) error {
	return c.checkSharedNegativeKeywordListTypes(ctx, lists)
}

// ChangeCampaignSharedNegativeKeywordLists attaches and detaches shared negative keyword lists in
// ONE atomic campaignSharedSets:mutate, sent once: a create per attach, then a remove per detach.
// The caller must have validated the attaches (ValidateSharedNegativeKeywordListNames,
// CheckSharedNegativeKeywordLists) and proven each detach is attached to this campaign
// (ListCampaignSharedNegativeKeywordLists). Errors are RemoveCampaignNegativeKeywords'.
func (c *Client) ChangeCampaignSharedNegativeKeywordLists(ctx context.Context, campaignID string, attach, detach []string) error {
	if err := c.validateAccountIDs(); err != nil {
		return &notAttemptedNegativeKeywordError{err: err}
	}
	if err := ValidateCampaignID(campaignID); err != nil {
		return &notAttemptedNegativeKeywordError{err: err}
	}
	if len(attach)+len(detach) == 0 {
		return nil
	}
	prefix := "customers/" + c.account.CustomerID + "/sharedSets/"
	campaignResource := "customers/" + c.account.CustomerID + "/campaigns/" + campaignID
	want := make([]string, 0, len(attach)+len(detach))
	ops := make([]negativeEditOperation, 0, len(attach)+len(detach))
	for _, name := range attach {
		id := strings.TrimPrefix(name, prefix)
		if id == name || canonicalCampaignID(id) == "" {
			return &notAttemptedNegativeKeywordError{err: fmt.Errorf("google-ads: shared negative keyword list %q is not a shared set of account %s", capForError(name), c.account.CustomerID)}
		}
		want = append(want, "customers/"+c.account.CustomerID+"/campaignSharedSets/"+campaignID+"~"+id)
		ops = append(ops, negativeEditOperation{Create: campaignSharedSetCreate{Campaign: campaignResource, SharedSet: name}})
	}
	for _, name := range detach {
		id := strings.TrimPrefix(name, prefix)
		if id == name || canonicalCampaignID(id) == "" {
			return &notAttemptedNegativeKeywordError{err: fmt.Errorf("google-ads: shared negative keyword list %q is not a shared set of account %s", capForError(name), c.account.CustomerID)}
		}
		link := "customers/" + c.account.CustomerID + "/campaignSharedSets/" + campaignID + "~" + id
		want = append(want, link)
		ops = append(ops, negativeEditOperation{Remove: link})
	}
	return c.sendNegativeEdit(ctx, "campaignSharedSets:mutate", "shared negative keyword list change", campaignID, ops,
		func(i int, resourceName string) bool { return resourceName == want[i] })
}

// sendNegativeEdit sends one atomic :mutate and verifies the acknowledgement: one result per
// operation, each naming what its operation addressed (matches). It shares the outcome markers of
// the negative keyword add (mutateCampaignNegativeKeywords).
func (c *Client) sendNegativeEdit(ctx context.Context, endpoint, what, campaignID string, ops []negativeEditOperation, matches func(i int, resourceName string) bool) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return &notAttemptedNegativeKeywordError{err: fmt.Errorf("google-ads %s aborted before any request (context already done; campaign %s unchanged): %w", what, campaignID, ctxErr)}
	}
	resp, err := c.doRequest(ctx, http.MethodPost, c.customerPath(endpoint), negativeEditRequest{Operations: ops}, false)
	if err != nil {
		if ProbeNotSent(err) || RequestNotTransmitted(err) {
			return &notAttemptedNegativeKeywordError{err: fmt.Errorf("google-ads %s was not sent (campaign %s unchanged): %w", what, campaignID, err)}
		}
		if createOutcomeAmbiguous(err) {
			return &unconfirmedNegativeKeywordError{err: fmt.Errorf("google-ads %s UNCONFIRMED (campaign %s; it may have been applied — verify in Google Ads before retrying): %w", what, campaignID, err)}
		}
		return fmt.Errorf("google-ads %s failed (campaign %s; the batch is atomic, so nothing changed): %w", what, campaignID, err)
	}
	// encoding/json keeps the last of two keys that fold together, so a body naming two
	// resourceNames (or carrying bytes the decoder silently rewrites) cannot vouch for what was
	// applied: it is unconfirmed, like a malformed one.
	if !utf8.Valid(resp) || hasUnpairedSurrogateEscape(resp) || hasDuplicateKeys(resp) {
		return &unconfirmedNegativeKeywordError{err: fmt.Errorf("google-ads %s UNCONFIRMED (campaign %s; 2xx with an ambiguous mutate response: invalid UTF-8, an unpaired surrogate escape or a repeated key — verify in Google Ads before retrying)", what, campaignID)}
	}
	var mr mutateResponse
	if uErr := json.Unmarshal(resp, &mr); uErr != nil || len(mr.Results) != len(ops) {
		return &unconfirmedNegativeKeywordError{err: fmt.Errorf("google-ads %s UNCONFIRMED (campaign %s; 2xx with a malformed/short mutate response — verify in Google Ads before retrying)", what, campaignID)}
	}
	for i, r := range mr.Results {
		if !matches(i, r.ResourceName) {
			return &unconfirmedNegativeKeywordError{err: fmt.Errorf("google-ads %s UNCONFIRMED (campaign %s; result %d names %q, not what its operation addressed — verify in Google Ads before retrying)", what, campaignID, i, r.ResourceName)}
		}
	}
	return nil
}
