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

// ---------------------------------------------------------------------------
// Ad Strength readback (#768): Google's own rating of a campaign's ads, read live.
//
// This service creates every Google campaign PAUSED, so the operator never meets Google's
// Ad Strength panel before enabling one; the copy rules say to keep fixing the ads until it
// reads EXCELLENT. This read surfaces the rating, and Google's own suggestions for raising
// it, for ONE campaign the caller already owns.
//
// Strictly read-only: three GAQL searches, nothing mutated and nothing persisted.
// ---------------------------------------------------------------------------

const (
	// maxAdStrengthRows caps EACH of the two reads (ads, asset groups). One row past the cap
	// is fetched as the truncation probe, as GetKeywordPerformance does. A campaign this
	// service creates holds a handful of ad groups with one or two ads each, so the cap is a
	// bound on a malformed or hand-edited campaign, not on the ordinary case.
	maxAdStrengthRows = 50
	// maxAdStrengthActionItems caps the suggestions kept per ad. Google returns a few; the cap
	// bounds the response if it ever returns many.
	maxAdStrengthActionItems = 20
)

// adStrengthValues is Google's AdStrengthEnum (v23; unchanged at v26). A value outside it is reported as
// UNKNOWN rather than passed through, so the API can declare a closed enum without a new
// upstream value failing the whole response.
var adStrengthValues = map[string]struct{}{
	"UNSPECIFIED": {}, "UNKNOWN": {}, "PENDING": {}, "NO_ADS": {},
	"POOR": {}, "AVERAGE": {}, "GOOD": {}, "EXCELLENT": {},
}

// policyApprovalStatusValues is Google's PolicyApprovalStatusEnum and
// policyReviewStatusValues its PolicyReviewStatusEnum (both v23; unchanged at v26), for the ad's policy summary (#814).
// A value outside either is reported as UNKNOWN, as adStrengthValues does.
var (
	policyApprovalStatusValues = map[string]struct{}{
		"UNSPECIFIED": {}, "UNKNOWN": {}, "DISAPPROVED": {}, "APPROVED_LIMITED": {},
		"APPROVED": {}, "AREA_OF_INTEREST_ONLY": {},
	}
	policyReviewStatusValues = map[string]struct{}{
		"UNSPECIFIED": {}, "UNKNOWN": {}, "REVIEW_IN_PROGRESS": {}, "REVIEWED": {},
		"UNDER_APPEAL": {}, "ELIGIBLE_MAY_SERVE": {},
	}
)

// AdStrengthAd is one ad's rating. AdStrength is nil when Google returned no rating at all:
// that is "not rated", never POOR. ApprovalStatus and ReviewStatus are the ad's policy summary
// (#814), nil when Google returned none.
type AdStrengthAd struct {
	AdGroupID      string
	AdGroupName    string
	AdID           string
	AdType         string
	Status         string
	AdStrength     *string
	ActionItems    []string
	ApprovalStatus *string
	ReviewStatus   *string
}

// AdStrengthAssetGroup is one Performance Max asset group's rating. PMax rates the asset
// group, not an ad, and returns no action items.
type AdStrengthAssetGroup struct {
	AssetGroupID   string
	AssetGroupName string
	Status         string
	AdStrength     *string
}

// AdStrength is the whole readback for one campaign. Truncated reports that either read hit
// its cap.
type AdStrength struct {
	CampaignID  string
	Ads         []AdStrengthAd
	AssetGroups []AdStrengthAssetGroup
	Truncated   bool
}

// gaqlAdStrengthAdRow is one googleAds:search row of the ad query. int64 ids arrive as JSON
// strings, as everywhere in this package.
type gaqlAdStrengthAdRow struct {
	Campaign struct {
		ID string `json:"id"`
	} `json:"campaign"`
	AdGroup struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"adGroup"`
	AdGroupAd struct {
		Status      string   `json:"status"`
		AdStrength  *string  `json:"adStrength"`
		ActionItems []string `json:"actionItems"`
		// PolicySummary is ad_group_ad.policy_summary (#814): enums, so names as strings.
		PolicySummary struct {
			ApprovalStatus *string `json:"approvalStatus"`
			ReviewStatus   *string `json:"reviewStatus"`
		} `json:"policySummary"`
		Ad struct {
			ID   string `json:"id"`
			Type string `json:"type"`
		} `json:"ad"`
	} `json:"adGroupAd"`
}

// gaqlAdStrengthCampaignRow is one row of the campaign existence check.
type gaqlAdStrengthCampaignRow struct {
	Campaign struct {
		ID string `json:"id"`
	} `json:"campaign"`
}

// gaqlAdStrengthAssetGroupRow is one row of the asset group query.
type gaqlAdStrengthAssetGroupRow struct {
	Campaign struct {
		ID string `json:"id"`
	} `json:"campaign"`
	AssetGroup struct {
		ID         string  `json:"id"`
		Name       string  `json:"name"`
		Status     string  `json:"status"`
		AdStrength *string `json:"adStrength"`
	} `json:"assetGroup"`
}

// normaliseAdStrength maps an upstream value into the closed vocabulary. nil stays nil.
func normaliseAdStrength(v *string) *string {
	return normaliseClosedEnum(v, adStrengthValues)
}

// normaliseClosedEnum maps an upstream enum name into the closed vocabulary values: nil stays
// nil, a name outside it becomes UNKNOWN.
func normaliseClosedEnum(v *string, values map[string]struct{}) *string {
	if v == nil {
		return nil
	}
	if _, ok := values[*v]; ok {
		s := *v
		return &s
	}
	u := "UNKNOWN"
	return &u
}

// cleanActionItems drops blank suggestions and caps the list. Order is Google's.
func cleanActionItems(items []string) []string {
	out := make([]string, 0, min(len(items), maxAdStrengthActionItems))
	for _, it := range items {
		if strings.TrimSpace(it) == "" {
			continue
		}
		if len(out) == maxAdStrengthActionItems {
			break
		}
		out = append(out, it)
	}
	return out
}

// decodeAdStrengthRow runs the decode-integrity guards GetCampaignSettings runs before
// unmarshalling: names and suggestions are shown to an operator, so a row that would decode
// with substituted characters, or that declares a key twice, is refused rather than shown.
func (c *Client) decodeAdStrengthRow(raw json.RawMessage, i int, what string, into any) error {
	return c.decodeGuardedRow(raw, i, "ad strength", what, into)
}

// decodeGuardedRow is decodeAdStrengthRow for any read that shows a row's text to an operator
// (the ad strength and search terms reads): op names the read in the error.
func (c *Client) decodeGuardedRow(raw json.RawMessage, i int, op, what string, into any) error {
	if !utf8.Valid(raw) || hasUnpairedSurrogateEscape(raw) {
		return fmt.Errorf("google-ads %s: %s row %d cannot survive JSON decoding intact (malformed UTF-8 or an unpaired surrogate escape)", op, what, i)
	}
	if hasDuplicateKeys(raw) {
		return fmt.Errorf("google-ads %s: %s row %d declares the same JSON key twice; refusing to trust this response", op, what, i)
	}
	if err := json.Unmarshal(raw, into); err != nil {
		return &transportError{
			Method: http.MethodPost,
			Path:   c.customerPath("googleAds:search"),
			Err:    fmt.Errorf("decode %s row %d: %w", what, i, err),
		}
	}
	return nil
}

// GetAdStrength reads Google's Ad Strength for every live ad, and every live Performance Max
// asset group, of ONE campaign.
//
// Two GAQL reads after the campaign check, each filtered on the campaign's own id and on ENABLED/PAUSED status (a
// removed ad or ad group is not one an operator can still fix). The filter is the request;
// every returned row is then checked to name that campaign, because the customer is shared
// across foundations and a filter Google did not honour would otherwise hand back another
// project's ads with a 200 (assertCampaignInScope, as the keyword read does).
//
// The asset group read runs for every campaign rather than only for PMax: the row does not
// reliably record the channel, and the read is cheap and returns nothing for a non-PMax one.
//
// The campaign itself is read FIRST, and only an ENABLED or PAUSED one is rated. Without that, a
// campaign deleted upstream reads as "no ads" (both searches return nothing), and a REMOVED one
// reads as live, because removing a campaign does not change its ad groups' or ads' status.
// Contract, mirroring GetCampaignSettings:
//
//   - a live campaign          -> (ad strength, nil)
//   - absent or removed        -> (nil, nil)   — the caller reports the campaign as gone
//   - anything unverifiable    -> (nil, error)
func (c *Client) GetAdStrength(ctx context.Context, campaignID string) (*AdStrength, error) {
	if err := c.validateAccountIDs(); err != nil {
		return nil, err
	}
	// Validated before interpolation: campaign.id is an int64 in GAQL, compared unquoted, and
	// GAQL has no parameters, so only a proven canonical id may reach the query string.
	scope, inScope, err := campaignScopePredicate([]string{campaignID}, "get ad strength")
	if err != nil {
		return nil, err
	}
	live := "('" + StatusEnabled + "', '" + StatusPaused + "')"

	campRows, err := c.gaqlSearch(ctx, "SELECT campaign.id FROM campaign WHERE "+scope+" AND campaign.status IN "+live)
	if err != nil {
		return nil, fmt.Errorf("google-ads ad strength: %w", err)
	}
	if len(campRows) == 0 {
		return nil, nil
	}
	// The filter is on a unique id, so more than one row means the response is not what it seems.
	if len(campRows) > 1 {
		return nil, fmt.Errorf("google-ads ad strength: expected at most 1 campaign row, got %d; refusing to trust this response", len(campRows))
	}
	var camp gaqlAdStrengthCampaignRow
	if err := c.decodeAdStrengthRow(campRows[0], 0, "campaign", &camp); err != nil {
		return nil, err
	}
	if err := assertCampaignInScope(camp.Campaign.ID, inScope, "get ad strength: campaign row"); err != nil {
		return nil, err
	}

	adQuery := fmt.Sprintf(
		"SELECT campaign.id, ad_group.id, ad_group.name, "+
			"ad_group_ad.ad.id, ad_group_ad.ad.type, ad_group_ad.status, "+
			"ad_group_ad.ad_strength, ad_group_ad.action_items, "+
			"ad_group_ad.policy_summary.approval_status, ad_group_ad.policy_summary.review_status "+
			"FROM ad_group_ad "+
			"WHERE %s AND ad_group.status IN %s AND ad_group_ad.status IN %s "+
			"ORDER BY ad_group.id, ad_group_ad.ad.id "+
			"LIMIT %d",
		scope, live, live, maxAdStrengthRows+1,
	)
	adRows, err := c.gaqlSearch(ctx, adQuery)
	if err != nil {
		return nil, fmt.Errorf("google-ads ad strength: %w", err)
	}
	out := &AdStrength{
		CampaignID:  campaignID,
		Ads:         make([]AdStrengthAd, 0, min(len(adRows), maxAdStrengthRows)),
		AssetGroups: []AdStrengthAssetGroup{},
	}
	// Every row is decoded and scope-checked, the probe row included; only the append is
	// capped. Slicing first would let the one row that proves the filter was not honoured
	// skip the check (the rule GetKeywordPerformance states).
	for i, raw := range adRows {
		var row gaqlAdStrengthAdRow
		if err := c.decodeAdStrengthRow(raw, i, "ad", &row); err != nil {
			return nil, err
		}
		if err := assertCampaignInScope(row.Campaign.ID, inScope, fmt.Sprintf("get ad strength: ad row %d", i)); err != nil {
			return nil, err
		}
		if strings.TrimSpace(row.AdGroup.ID) == "" || strings.TrimSpace(row.AdGroupAd.Ad.ID) == "" {
			return nil, fmt.Errorf("google-ads ad strength: ad row %d is missing its ad group or ad id", i)
		}
		if i >= maxAdStrengthRows {
			out.Truncated = true
			continue
		}
		out.Ads = append(out.Ads, AdStrengthAd{
			AdGroupID:   row.AdGroup.ID,
			AdGroupName: row.AdGroup.Name,
			AdID:        row.AdGroupAd.Ad.ID,
			AdType:      row.AdGroupAd.Ad.Type,
			Status:      row.AdGroupAd.Status,
			AdStrength:  normaliseAdStrength(row.AdGroupAd.AdStrength),
			ActionItems: cleanActionItems(row.AdGroupAd.ActionItems),
			ApprovalStatus: normaliseClosedEnum(row.AdGroupAd.PolicySummary.ApprovalStatus,
				policyApprovalStatusValues),
			ReviewStatus: normaliseClosedEnum(row.AdGroupAd.PolicySummary.ReviewStatus,
				policyReviewStatusValues),
		})
	}

	agQuery := fmt.Sprintf(
		"SELECT campaign.id, asset_group.id, asset_group.name, asset_group.status, "+
			"asset_group.ad_strength "+
			"FROM asset_group "+
			"WHERE %s AND asset_group.status IN %s "+
			"ORDER BY asset_group.id "+
			"LIMIT %d",
		scope, live, maxAdStrengthRows+1,
	)
	agRows, err := c.gaqlSearch(ctx, agQuery)
	if err != nil {
		return nil, fmt.Errorf("google-ads ad strength: %w", err)
	}
	for i, raw := range agRows {
		var row gaqlAdStrengthAssetGroupRow
		if err := c.decodeAdStrengthRow(raw, i, "asset group", &row); err != nil {
			return nil, err
		}
		if err := assertCampaignInScope(row.Campaign.ID, inScope, fmt.Sprintf("get ad strength: asset group row %d", i)); err != nil {
			return nil, err
		}
		if strings.TrimSpace(row.AssetGroup.ID) == "" {
			return nil, fmt.Errorf("google-ads ad strength: asset group row %d is missing its id", i)
		}
		if i >= maxAdStrengthRows {
			out.Truncated = true
			continue
		}
		out.AssetGroups = append(out.AssetGroups, AdStrengthAssetGroup{
			AssetGroupID:   row.AssetGroup.ID,
			AssetGroupName: row.AssetGroup.Name,
			Status:         row.AssetGroup.Status,
			AdStrength:     normaliseAdStrength(row.AssetGroup.AdStrength),
		})
	}
	return out, nil
}
