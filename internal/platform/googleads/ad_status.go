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

// Pause or resume ONE ad (C17 step 1, G31, #1021), and the read that lists a campaign's ads. The
// campaign cascade (UpdateAdGroupsAndAdsStatus) changes ad groups and ads together; this changes
// one adGroupAd's status and nothing else.

// ErrAdStatusRefused marks an ad status adGroupAds:mutate that Google DEFINITELY refused as a bad
// request (a 400 that is not only CONCURRENT_MODIFICATION, not after a retried 429): nothing was
// changed. Google's own error codes are not surfaced.
var ErrAdStatusRefused = errors.New("google ads refused the ad status change")

// maxCampaignAds bounds the ad read. An LFX campaign has a handful of ads; a read that returns more
// is refused rather than cut short, because the lever and the campaign resume both need EVERY ad
// of the campaign to decide safely.
const maxCampaignAds = 1000

// CampaignAds is a campaign's status, channel and ads as Google reports them.
type CampaignAds struct {
	// Status is campaign.status (ENABLED, PAUSED, REMOVED); empty when not reported.
	Status string
	// ChannelType is campaign.advertising_channel_type; empty when not reported.
	ChannelType string
	// Ads are every ad of the campaign, REMOVED ones included, ordered by ad group then ad.
	Ads []CampaignAd
}

// CampaignAd is one adGroupAd of the campaign.
type CampaignAd struct {
	AdGroupID     string
	AdGroupName   string
	AdGroupStatus string
	AdID          string
	AdType        string
	Status        string
}

type gaqlAdStatusCampaignRow struct {
	Campaign struct {
		ID                     string `json:"id"`
		Status                 string `json:"status"`
		AdvertisingChannelType string `json:"advertisingChannelType"`
	} `json:"campaign"`
}

type gaqlAdStatusAdRow struct {
	Campaign struct {
		ID string `json:"id"`
	} `json:"campaign"`
	AdGroup struct {
		ID     string `json:"id"`
		Name   string `json:"name"`
		Status string `json:"status"`
	} `json:"adGroup"`
	AdGroupAd struct {
		Status string `json:"status"`
		Ad     struct {
			ID   string `json:"id"`
			Type string `json:"type"`
		} `json:"ad"`
	} `json:"adGroupAd"`
}

// ListCampaignAds reads a campaign's status and channel, then every one of its ads with its ad
// group. A pure read. Returns (nil, nil) when Google holds no such campaign. REMOVED campaigns and
// ads are included so the caller can refuse them by status. Every row must name the requested
// campaign and carry numeric ids, or the read is refused; so is a read past maxCampaignAds.
//
// VERSION-SCOPED to googleAdsAPIVersion: every field is Selectable on ad_group_ad at v26.
func (c *Client) ListCampaignAds(ctx context.Context, campaignID string) (*CampaignAds, error) {
	if err := c.validateAccountIDs(); err != nil {
		return nil, err
	}
	if err := ValidateCampaignID(campaignID); err != nil {
		return nil, err
	}
	const op = "campaign ads"
	campRows, err := c.gaqlSearch(ctx, "SELECT campaign.id, campaign.status, campaign.advertising_channel_type FROM campaign WHERE campaign.id = "+campaignID+
		" AND campaign.status IN ('"+StatusEnabled+"', '"+StatusPaused+"', '"+StatusRemoved+"')")
	if err != nil {
		return nil, fmt.Errorf("google-ads %s: %w", op, err)
	}
	if len(campRows) == 0 {
		return nil, nil
	}
	if len(campRows) > 1 {
		return nil, fmt.Errorf("google-ads %s: expected at most 1 campaign row for campaign %s, got %d; refusing to trust this response", op, campaignID, len(campRows))
	}
	var camp gaqlAdStatusCampaignRow
	if err := c.decodeGuardedRow(campRows[0], 0, op, "campaign", &camp); err != nil {
		return nil, err
	}
	if camp.Campaign.ID != campaignID {
		return nil, fmt.Errorf("google-ads %s: asked for campaign %s, the row reports %q", op, campaignID, camp.Campaign.ID)
	}
	out := &CampaignAds{
		Status:      strings.TrimSpace(camp.Campaign.Status),
		ChannelType: strings.TrimSpace(camp.Campaign.AdvertisingChannelType),
		Ads:         []CampaignAd{},
	}
	adRows, err := c.gaqlSearch(ctx, fmt.Sprintf("SELECT campaign.id, ad_group.id, ad_group.name, ad_group.status, "+
		"ad_group_ad.ad.id, ad_group_ad.ad.type, ad_group_ad.status FROM ad_group_ad WHERE campaign.id = %s "+
		// Opt REMOVED ads and ad groups in explicitly, as the campaign read does, so a removed ad is
		// listed with its status rather than silently missing.
		"AND ad_group.status IN ('ENABLED', 'PAUSED', 'REMOVED') "+
		"AND ad_group_ad.status IN ('ENABLED', 'PAUSED', 'REMOVED') "+
		"ORDER BY ad_group.id, ad_group_ad.ad.id LIMIT %d", campaignID, maxCampaignAds+1))
	if err != nil {
		return nil, fmt.Errorf("google-ads %s: %w", op, err)
	}
	if len(adRows) > maxCampaignAds {
		return nil, fmt.Errorf("google-ads %s: campaign %s has more than %d ads; refusing to act on a partial list", op, campaignID, maxCampaignAds)
	}
	seen := make(map[string]bool, len(adRows))
	for i, raw := range adRows {
		var row gaqlAdStatusAdRow
		if err := c.decodeGuardedRow(raw, i, op, "ad", &row); err != nil {
			return nil, err
		}
		if row.Campaign.ID != campaignID {
			return nil, fmt.Errorf("google-ads %s: ad row %d reports campaign %q, not %s; the campaign filter was not honoured", op, i, row.Campaign.ID, campaignID)
		}
		if !numericID(row.AdGroup.ID) || !numericID(row.AdGroupAd.Ad.ID) {
			return nil, fmt.Errorf("google-ads %s: ad row %d does not carry a numeric ad group and ad id", op, i)
		}
		key := row.AdGroup.ID + "~" + row.AdGroupAd.Ad.ID
		if seen[key] {
			return nil, fmt.Errorf("google-ads %s: ad %s is reported twice; refusing to trust this response", op, key)
		}
		seen[key] = true
		out.Ads = append(out.Ads, CampaignAd{
			AdGroupID:     row.AdGroup.ID,
			AdGroupName:   row.AdGroup.Name,
			AdGroupStatus: strings.TrimSpace(row.AdGroup.Status),
			AdID:          row.AdGroupAd.Ad.ID,
			AdType:        strings.TrimSpace(row.AdGroupAd.Ad.Type),
			Status:        strings.TrimSpace(row.AdGroupAd.Status),
		})
	}
	return out, nil
}

// UpdateAdStatus sets ONE ad's status (ENABLED or PAUSED) in ONE adGroupAds:mutate with the mask
// "status", the operation the campaign cascade sends per ad. The caller has read the ad on this
// connection and checked it belongs to the campaign. Sent idempotent: re-applying the same status
// converges. A definite 400 wraps ErrAdStatusRefused; a failure after a 429 retry, a transport
// failure, or a 2xx that does not name the ad is UNCONFIRMED (IsOutcomeUnconfirmed).
//
// NOT probed live on its own: the operation is UpdateAdGroupsAndAdsStatus's, which the campaign
// toggle sends today. The deployment gate stays off until a probe on a paused campaign passes.
func (c *Client) UpdateAdStatus(ctx context.Context, adGroupID, adID, status string) error {
	if err := c.validateAccountIDs(); err != nil {
		return err
	}
	if status != StatusEnabled && status != StatusPaused {
		return fmt.Errorf("google-ads: unsupported ad status %q (want %s or %s)", status, StatusEnabled, StatusPaused)
	}
	adGroupID, adID = strings.TrimSpace(adGroupID), strings.TrimSpace(adID)
	if !numericID(adGroupID) || !numericID(adID) {
		return fmt.Errorf("google-ads: ad group id %q and ad id %q must be numeric", adGroupID, adID)
	}
	name := "customers/" + c.account.CustomerID + "/adGroupAds/" + adGroupID + "~" + adID
	req := mutateRequest{Operations: []mutateOperation{{
		Update:     adGroupAdStatusUpdate{ResourceName: name, Status: status},
		UpdateMask: "status",
	}}}
	body, retries, err := c.doRequestCounted(ctx, http.MethodPost, c.customerPath("adGroupAds:mutate"), req, true)
	if err != nil {
		err = retriedUnconfirmed("ad status update", retries,
			fmt.Errorf("google-ads ad %s~%s status update to %s failed: %w", adGroupID, adID, status, err))
		var ae *apiError
		if !IsOutcomeUnconfirmed(err) && errors.As(err, &ae) && ae.StatusCode == http.StatusBadRequest &&
			!onlyConcurrentModification(ae.ErrorCodes) {
			return fmt.Errorf("%w: %w", ErrAdStatusRefused, err)
		}
		return err
	}
	if hasDuplicateKeys(body) {
		return &unconfirmedAdStatusMutateError{err: fmt.Errorf("google-ads ad %s~%s status update was acknowledged with a response that declares a key twice", adGroupID, adID)}
	}
	if cerr := c.checkStatusMutateResults(body, "adGroupAds", "ad", []string{name}, false); cerr != nil {
		return &unconfirmedAdStatusMutateError{err: cerr}
	}
	return nil
}

// unconfirmedAdStatusMutateError marks an ad status mutate Google accepted but did not acknowledge
// usably: the change may have been applied.
type unconfirmedAdStatusMutateError struct{ err error }

func (e *unconfirmedAdStatusMutateError) Error() string     { return e.err.Error() }
func (e *unconfirmedAdStatusMutateError) Unwrap() error     { return e.err }
func (e *unconfirmedAdStatusMutateError) Unconfirmed() bool { return true }
