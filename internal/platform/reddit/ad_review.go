// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package reddit

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"slices"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/identityjson"
)

// Ad effective_status values the account monitor's ad review read asks for (#858). Reddit's ad
// schema (components_schema_ad, get-ad) documents both: PENDING_APPROVAL while its review holds
// the ad, REJECTED once the review refused it.
const (
	AdEffectiveStatusRejected        = "REJECTED"
	AdEffectiveStatusPendingApproval = "PENDING_APPROVAL"
)

// MaxAdRejectionReasons bounds the rejection reasons one campaign reports, so an account with many
// rejected ads cannot grow a monitor row without limit.
const MaxAdRejectionReasons = 10

// AdRejectionReasonOther stands for a rejection_reason this read will not echo: not a string, or
// not the upper-case token Reddit's enum uses.
const AdRejectionReasonOther = "OTHER"

// rejectionReasonRE is the shape of Reddit's rejection_reason enum values (BROKEN_URL, CONTENT,
// ...). A value outside it is reported as AdRejectionReasonOther: it is upstream text that reaches
// the monitor view.
var rejectionReasonRE = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)

// AdReview is the review state of one campaign's ads, from ReadAdReview.
type AdReview struct {
	// Rejected and PendingApproval count the campaign's ads whose effective_status is REJECTED and
	// PENDING_APPROVAL.
	Rejected        int
	PendingApproval int
	// RejectionReasons are the distinct rejection_reason values of the rejected ads, sorted, at
	// most MaxAdRejectionReasons. A rejected ad with no reason adds none.
	RejectionReasons []string
}

// adReviewElement is the part of a Reddit ad (components_schema_ad) the review read uses.
// rejection_reason is raw so a non-string value is told apart from an absent one.
type adReviewElement struct {
	ID              string          `json:"id"`
	CampaignID      string          `json:"campaign_id"`
	EffectiveStatus *string         `json:"effective_status"`
	RejectionReason json.RawMessage `json:"rejection_reason"`
}

// ReadAdReview lists the account's ads that Reddit's review rejected or still holds (GET
// /ad_accounts/{id}/ads?effective_status=REJECTED,PENDING_APPROVAL, every page, capped like the
// campaign list) and groups them by campaign. A campaign with no such ad is absent from the map:
// the caller reads absence as a measured zero, so only a complete, trusted listing is returned.
// A page with a repeated JSON key, a missing, null or non-array `data`, an ad without a campaign id
// or id or with a missing, null or empty effective_status, or an ad listed twice fails the read; an ad in any other effective_status (a filter Reddit did not apply) is skipped, not
// counted.
func (c *Client) ReadAdReview(ctx context.Context, accountID string) (map[string]AdReview, error) {
	if err := ValidateAccountID(accountID); err != nil {
		return nil, err
	}
	path := "/ad_accounts/" + accountID + "/ads?effective_status=" + AdEffectiveStatusRejected + "," + AdEffectiveStatusPendingApproval
	out := map[string]AdReview{}
	reasons := map[string]map[string]struct{}{}
	seen := map[string]struct{}{}
	err := c.walkPages(ctx, http.MethodGet, path, nil, func(page int, resp *apiResponse) error {
		// The page is checked RAW before anything is decoded: encoding/json resolves a repeated key
		// (exact or case-folded) in favour of the last value, so a repeated `data` could swap the
		// listing for an empty one and a repeated `effective_status` could hide a rejected ad, and
		// either would publish a false zero.
		if err := identityjson.Check(resp.raw); err != nil {
			return fmt.Errorf("page %d: ad-list response is ambiguous: %w", page, err)
		}
		// Only an actual array is a listing. A missing or null `data` is no listing at all, and
		// reading it as empty would report a measured zero that was never measured.
		trimmed := bytes.TrimSpace(resp.Data)
		if len(trimmed) == 0 || trimmed[0] != '[' {
			return fmt.Errorf("page %d: ad-list response has no data array (%d bytes)", page, len(resp.Data))
		}
		var ads []adReviewElement
		if err := json.Unmarshal(trimmed, &ads); err != nil {
			return fmt.Errorf("page %d: malformed ad-list response (%d bytes)", page, len(resp.Data))
		}
		for i, ad := range ads {
			if ad.ID == "" || ValidateCampaignID(ad.CampaignID) != nil {
				return fmt.Errorf("page %d: ad %d has no usable id or campaign id", page, i)
			}
			if _, dup := seen[ad.ID]; dup {
				return fmt.Errorf("page %d: ad list returned the same ad twice", page)
			}
			seen[ad.ID] = struct{}{}
			// An ad whose status is missing, null or empty has an unknown review state: skipping it
			// could publish a measured zero for a campaign whose ad is in fact rejected.
			if ad.EffectiveStatus == nil || *ad.EffectiveStatus == "" {
				return fmt.Errorf("page %d: ad %d has no effective_status", page, i)
			}
			r := out[ad.CampaignID]
			switch *ad.EffectiveStatus {
			case AdEffectiveStatusRejected:
				r.Rejected++
				if reason, ok := rejectionReason(ad.RejectionReason); ok {
					if reasons[ad.CampaignID] == nil {
						reasons[ad.CampaignID] = map[string]struct{}{}
					}
					reasons[ad.CampaignID][reason] = struct{}{}
				}
			case AdEffectiveStatusPendingApproval:
				r.PendingApproval++
			default:
				continue
			}
			out[ad.CampaignID] = r
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read ad review: %w", err)
	}
	for id, set := range reasons {
		list := make([]string, 0, len(set))
		for reason := range set {
			list = append(list, reason)
		}
		slices.Sort(list)
		if len(list) > MaxAdRejectionReasons {
			list = list[:MaxAdRejectionReasons]
		}
		r := out[id]
		r.RejectionReasons = list
		out[id] = r
	}
	return out, nil
}

// rejectionReason reads one ad's rejection_reason: ok=false when it is absent or null, the value
// when it is an enum-shaped string, and AdRejectionReasonOther for anything else.
func rejectionReason(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil || !rejectionReasonRE.MatchString(s) {
		return AdRejectionReasonOther, true
	}
	return s, true
}
