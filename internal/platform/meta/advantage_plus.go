// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

// FieldAdvantagePlus is the metaConfig field that asks for an Advantage+ sales or leads campaign (#1233).
//
// Meta has no campaign type for it. A campaign counts as one because of its settings
// (https://developers.facebook.com/docs/marketing-api/advantage-campaigns, read 2026-12-29): a sales or leads
// objective, the budget on the campaign, no placement targeting, and an Advantage+ audience on at least one
// ad set. One setting off turns the whole state off without an error. So the field changes no request body:
// it refuses a create that would not count, and reads back what Meta decided.
const FieldAdvantagePlus = "advantagePlus"

// The advantage_state values of a campaign that counts, and of one that does not.
const (
	AdvantageStateSales    = "ADVANTAGE_PLUS_SALES"
	AdvantageStateLeads    = "ADVANTAGE_PLUS_LEADS"
	AdvantageStateDisabled = "DISABLED"
)

// advantageStateTimeout caps the state read, throttle retries included. The ads are created after it, so a
// slow read must not use up the time the create has left.
const advantageStateTimeout = 10 * time.Second

// advantageStateRE is the form of Meta's state values; anything else is not recorded.
var advantageStateRE = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)

// CheckAdvantagePlus refuses AdvantagePlus beside settings Meta does not count as Advantage+, naming the
// one to change. Without AdvantagePlus it refuses nothing.
func CheckAdvantagePlus(in CampaignInput) error {
	if !in.AdvantagePlus {
		return nil
	}
	objective := defaultObjective(strings.ToLower(strings.TrimSpace(in.Objective)))
	set := func(s string) bool { return strings.TrimSpace(s) != "" }
	audiences := []*AudienceTargeting{in.Targeting}
	if len(in.AdSets) > 0 {
		audiences = nil
		for _, s := range in.AdSets {
			audiences = append(audiences, s.Targeting)
		}
	}
	for _, r := range []struct {
		broken bool
		reason string
	}{
		{objective != "conversions" && objective != "leads", "needs the conversions or leads objective"},
		{set(in.CallPhoneNumber), "cannot be combined with callPhoneNumber"},
		{objective == "leads" && !set(in.LeadFormID) && !set(in.ConversionEvent) && !set(in.CustomConversionID),
			"on the leads objective needs leadFormId, conversionEvent or customConversionId; without one the campaign runs as traffic"},
		{len(in.SpecialAdCategories) > 0, "cannot be combined with specialAdCategories"},
		{!in.CampaignBudget, "needs campaignBudget true"},
		{!in.Placements.Automatic, "needs advantagePlacements true"},
		{slices.ContainsFunc(audiences, func(t *AudienceTargeting) bool {
			return t != nil && (len(t.DevicePlatforms) > 0 || len(t.UserOS) > 0)
		}), "cannot be combined with targeting.devicePlatforms or targeting.userOs, which limit the placements"},
		{!slices.ContainsFunc(audiences, func(t *AudienceTargeting) bool {
			return t != nil && t.AdvantageAudience != nil && *t.AdvantageAudience
		}), "needs targeting.advantageAudience true, on at least one ad set"},
	} {
		if r.broken {
			return creativeOptionInvalid(FieldAdvantagePlus, "%s", r.reason)
		}
	}
	return nil
}

// GetAdvantageState reads whether Meta counts the campaign as Advantage+. It changes nothing. The state
// covers the ad sets, so read it after they exist.
func (c *Client) GetAdvantageState(ctx context.Context, campaignID string) (string, error) {
	if err := ValidateCampaignID(campaignID); err != nil {
		return "", err
	}
	raw, err := c.getChecked(ctx, "/"+campaignID+"?fields=id,advantage_state_info")
	if err != nil {
		return "", fmt.Errorf("meta: read campaign %s advantage state: %w", campaignID, err)
	}
	var resp struct {
		ID   string `json:"id"`
		Info struct {
			State string `json:"advantage_state"`
		} `json:"advantage_state_info"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return "", fmt.Errorf("meta: read campaign %s advantage state: the response could not be decoded", campaignID)
	}
	state := strings.TrimSpace(resp.Info.State)
	if resp.ID != campaignID || !advantageStateRE.MatchString(state) {
		return "", fmt.Errorf("meta: read campaign %s advantage state: the response names no state of that campaign", campaignID)
	}
	return state, nil
}

// advantageStateStep reads the state for a create that asked for Advantage+, and says it in a step. A
// failed read is a step too and leaves the state "": the campaign exists, so it never fails the create.
func (c *Client) advantageStateStep(ctx context.Context, in CampaignInput, campaignID string) (state string, steps []string) {
	if !in.AdvantagePlus {
		return "", nil
	}
	readCtx, cancel := context.WithTimeout(ctx, advantageStateTimeout)
	defer cancel()
	state, err := c.GetAdvantageState(readCtx, campaignID)
	switch {
	case err != nil:
		return "", []string{fmt.Sprintf("Warning: could not read whether Meta counts the campaign as Advantage+; check it in Meta Ads Manager: %s", stepSafeErrText(err, 300))}
	case state == AdvantageStateSales || state == AdvantageStateLeads:
		return state, []string{"Meta counts the campaign as Advantage+ (" + state + ")"}
	}
	return state, []string{"Warning: Meta does not count the campaign as Advantage+ (" + state + "); check its settings in Meta Ads Manager"}
}
