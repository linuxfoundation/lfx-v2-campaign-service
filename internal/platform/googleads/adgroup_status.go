// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// Pause or resume ONE ad group (C17, G31, #1111), and the read that lists a campaign's ad groups.
// The campaign cascade (UpdateAdGroupsAndAdsStatus) changes ad groups and ads together; this
// changes one adGroup's status and nothing else.

// ErrAdGroupStatusRefused marks an ad group status adGroups:mutate that Google DEFINITELY refused
// as a bad request (a 400 that is not only CONCURRENT_MODIFICATION, not after a retried 429):
// nothing was changed. Google's own error codes are not surfaced.
var ErrAdGroupStatusRefused = errors.New("google ads refused the ad group status change")

// maxCampaignAdGroups bounds the ad group read, as maxCampaignAds bounds the ad read: a read that
// returns more is refused rather than cut short.
const maxCampaignAdGroups = 1000

// CampaignAdGroup is one ad group of a campaign as Google reports it.
type CampaignAdGroup struct {
	ID     string
	Name   string
	Status string
}

type gaqlAdGroupStatusRow struct {
	Campaign struct {
		ID string `json:"id"`
	} `json:"campaign"`
	AdGroup struct {
		ID     string `json:"id"`
		Name   string `json:"name"`
		Status string `json:"status"`
	} `json:"adGroup"`
}

// ListCampaignAdGroups reads every ad group of a campaign, REMOVED ones included, ordered by id.
// A pure read. Unlike ListCampaignAds it lists a group that holds no ad. Every row must name the
// requested campaign, carry a numeric id and appear once, or the read is refused; so is a read past
// maxCampaignAdGroups.
//
// VERSION-SCOPED to googleAdsAPIVersion: every field is Selectable on ad_group at v26.
func (c *Client) ListCampaignAdGroups(ctx context.Context, campaignID string) ([]CampaignAdGroup, error) {
	if err := c.validateAccountIDs(); err != nil {
		return nil, err
	}
	if err := ValidateCampaignID(campaignID); err != nil {
		return nil, err
	}
	const op = "campaign ad groups"
	rows, err := c.gaqlSearch(ctx, fmt.Sprintf("SELECT campaign.id, ad_group.id, ad_group.name, ad_group.status FROM ad_group "+
		"WHERE campaign.id = %s AND ad_group.status IN ('ENABLED', 'PAUSED', 'REMOVED') ORDER BY ad_group.id LIMIT %d",
		campaignID, maxCampaignAdGroups+1))
	if err != nil {
		return nil, fmt.Errorf("google-ads %s: %w", op, err)
	}
	if len(rows) > maxCampaignAdGroups {
		return nil, fmt.Errorf("google-ads %s: campaign %s has more than %d ad groups; refusing to act on a partial list", op, campaignID, maxCampaignAdGroups)
	}
	out := make([]CampaignAdGroup, 0, len(rows))
	seen := make(map[string]bool, len(rows))
	for i, raw := range rows {
		var row gaqlAdGroupStatusRow
		if err := c.decodeGuardedRow(raw, i, op, "ad group", &row); err != nil {
			return nil, err
		}
		if row.Campaign.ID != campaignID {
			return nil, fmt.Errorf("google-ads %s: ad group row %d reports campaign %q, not %s; the campaign filter was not honoured", op, i, row.Campaign.ID, campaignID)
		}
		if !numericID(row.AdGroup.ID) {
			return nil, fmt.Errorf("google-ads %s: ad group row %d does not carry a numeric ad group id", op, i)
		}
		if seen[row.AdGroup.ID] {
			return nil, fmt.Errorf("google-ads %s: ad group %s is reported twice; refusing to trust this response", op, row.AdGroup.ID)
		}
		seen[row.AdGroup.ID] = true
		out = append(out, CampaignAdGroup{ID: row.AdGroup.ID, Name: row.AdGroup.Name, Status: strings.TrimSpace(row.AdGroup.Status)})
	}
	return out, nil
}

// UpdateAdGroupStatus sets ONE ad group's status (ENABLED or PAUSED) in ONE adGroups:mutate with
// the mask "status", the operation the campaign cascade sends per ad group. Its ads are not
// touched. The caller has read the group on this connection and checked it belongs to the
// campaign. Sent idempotent: re-applying the same status converges. A definite 400 wraps
// ErrAdGroupStatusRefused; a failure after a 429 retry, a transport failure, or a 2xx that does
// not name the group is UNCONFIRMED (IsOutcomeUnconfirmed).
//
// NOT probed live on its own: the operation is UpdateAdGroupsAndAdsStatus's first stage, which the
// campaign toggle sends today. The deployment gate stays off until a probe on a paused campaign
// passes (#1111).
func (c *Client) UpdateAdGroupStatus(ctx context.Context, adGroupID, status string) error {
	if err := c.validateAccountIDs(); err != nil {
		return err
	}
	if status != StatusEnabled && status != StatusPaused {
		return fmt.Errorf("google-ads: unsupported ad group status %q (want %s or %s)", status, StatusEnabled, StatusPaused)
	}
	adGroupID = strings.TrimSpace(adGroupID)
	if !numericID(adGroupID) {
		return fmt.Errorf("google-ads: ad group id %q must be numeric", adGroupID)
	}
	name := "customers/" + c.account.CustomerID + "/adGroups/" + adGroupID
	req := mutateRequest{Operations: []mutateOperation{{
		Update:     adGroupStatusUpdate{ResourceName: name, Status: status},
		UpdateMask: "status",
	}}}
	body, retries, err := c.doRequestCounted(ctx, http.MethodPost, c.customerPath("adGroups:mutate"), req, true)
	if err != nil {
		err = retriedUnconfirmed("ad group status update", retries,
			fmt.Errorf("google-ads ad group %s status update to %s failed: %w", adGroupID, status, err))
		var ae *apiError
		if !IsOutcomeUnconfirmed(err) && errors.As(err, &ae) && ae.StatusCode == http.StatusBadRequest &&
			!onlyConcurrentModification(ae.ErrorCodes) {
			return fmt.Errorf("%w: %w", ErrAdGroupStatusRefused, err)
		}
		return err
	}
	if hasDuplicateKeys(body) {
		return &unconfirmedAdStatusMutateError{err: fmt.Errorf("google-ads ad group %s status update was acknowledged with a response that declares a key twice", adGroupID)}
	}
	if cerr := c.checkStatusMutateResults(body, "adGroups", "ad group", []string{name}, true); cerr != nil {
		return &unconfirmedAdStatusMutateError{err: cerr}
	}
	return nil
}
