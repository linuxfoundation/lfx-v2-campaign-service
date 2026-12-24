// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
)

// UpdateAdSetsStatus is the status cascade of a campaign with several ad sets (#1161).
//
// ACTIVATE lists every ad set's ads before the first write and refuses (ErrCampaignNotServable) when
// one that is not held has none, or when none has any. It then activates each ad set's ads and the ad set, and the campaign last, so nothing
// serves until everything is ready. heldAdSetIDs and heldAdIDs, which an operator deliberately paused,
// are left as they are; the caller has read that they are not serving.
//
// PAUSE sends the campaign first, which stops delivery, then tries every ad set even when an earlier
// one failed, and returns the first failure. It holds nothing.
//
// Error classes are those of UpdateCampaignAndChildrenStatus.
func (c *Client) UpdateAdSetsStatus(ctx context.Context, campaignID string, adSetIDs []string, status string, heldAdSetIDs, heldAdIDs []string) error {
	campaignID = strings.TrimSpace(campaignID)
	if !numericIDRE.MatchString(campaignID) {
		return fmt.Errorf("meta: invalid campaign id %q: must be numeric", campaignID)
	}
	if len(adSetIDs) == 0 {
		if status == StatusActive {
			return fmt.Errorf("%w: meta campaign %s has no ad set left that can serve", ErrCampaignNotServable, campaignID)
		}
		return fmt.Errorf("meta: no ad set of campaign %s is known", campaignID)
	}
	for _, id := range adSetIDs {
		if !numericIDRE.MatchString(id) {
			return fmt.Errorf("meta: invalid ad set id %q: must be numeric", id)
		}
	}
	if status != StatusActive {
		if err := c.UpdateCampaignStatus(ctx, campaignID, status); err != nil {
			return err
		}
		var first error
		for _, id := range adSetIDs {
			if err := c.updateAdSetAndAds(ctx, id, status, true, false, nil); err != nil && first == nil {
				first = err
			}
		}
		return first
	}

	ads, total := make([][]string, len(adSetIDs)), 0
	for i, id := range adSetIDs {
		var err error
		if ads[i], err = c.listAdIDs(ctx, id); err != nil {
			// %v, not %w: nothing was changed, so the read's own ambiguity must not mark this
			// UNCONFIRMED (see updateAdSetAndAds).
			return fmt.Errorf("meta: ad discovery for ad set %s failed (nothing was mutated): %v", id, err)
		}
		total += len(ads[i])
		// A held ad set stays paused, so it needs no ad and must not stop the others.
		if len(ads[i]) == 0 && !slices.Contains(heldAdSetIDs, id) {
			return fmt.Errorf("%w: meta ad set %s has no ads, so it cannot serve; activate the campaign in Meta Ads Manager", ErrCampaignNotServable, id)
		}
	}
	if total == 0 {
		return fmt.Errorf("%w: no ad set of meta campaign %s has ads", ErrCampaignNotServable, campaignID)
	}
	mutated := false
	activate := func(stage, id string) error {
		if err := c.doRequest(ctx, http.MethodPost, "/"+id, map[string]any{"status": status}, nil); err != nil {
			return classifyCascadeErr(stage, err, mutated)
		}
		mutated = true
		return nil
	}
	for i, id := range adSetIDs {
		for _, adID := range ads[i] {
			if slices.Contains(heldAdIDs, adID) {
				continue
			}
			if err := activate("ad", adID); err != nil {
				return err
			}
		}
		if slices.Contains(heldAdSetIDs, id) {
			continue
		}
		if err := activate("ad set", id); err != nil {
			return err
		}
	}
	if err := c.UpdateCampaignStatus(ctx, campaignID, status); err != nil {
		return &partialCascadeError{stage: "campaign activate", err: err}
	}
	return nil
}
