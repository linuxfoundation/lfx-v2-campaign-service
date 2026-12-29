// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"slices"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// Several ad sets in one Meta campaign (#1161): metaConfig.adSets, each entry with its own name, budget,
// geoTargets and targeting in place of the campaign-level ones. Each entry goes through the checks and
// deployment gates of the campaign-level fields; a refusal names the entry.

func metaAdSetsInvalid(format string, args ...any) error {
	return domain.WrapPreflightRefusal(fmt.Errorf("%w: metaConfig.%s: %s", domain.ErrCreateConfigInvalid, meta.FieldAdSets, fmt.Sprintf(format, args...)))
}

// metaAdSetsField returns metaConfig.adSets as sent, nil when absent or null. Two case variants of the
// key are refused, as in decodeMetaConfigObject.
func metaAdSetsField(config json.RawMessage) (json.RawMessage, error) {
	fields, keys := metaConfigFields(config)
	var raw json.RawMessage
	var seen []string
	for _, k := range keys {
		if !strings.EqualFold(k, meta.FieldAdSets) {
			continue
		}
		if seen = append(seen, quoteKey(k)); len(seen) > 1 {
			return nil, metaAdSetsInvalid("more than one key (%s); send exactly one", strings.Join(seen, ", "))
		}
		if !isJSONNull(fields[k]) {
			raw = fields[k]
		}
	}
	return raw, nil
}

// decodeMetaAdSets decodes metaConfig.adSets strictly, after its gate. nil means none was sent. A
// campaign-level field an entry replaces is refused on its raw value, so one of the wrong type is not
// read as absent; null, a budget of 0 and an empty geoTargets are absent, as the stored config writes them.
// With campaignBudget (#1205) the campaign-level budget stays.
func decodeMetaAdSets(config json.RawMessage, campaignBudget bool) ([]meta.AdSetInput, error) {
	raw, err := metaAdSetsField(config)
	if err != nil || raw == nil {
		return nil, err
	}
	if os.Getenv(constants.EnvMetaAdSetsEnabled) != "true" {
		return nil, metaCreativeOptionDisabled(meta.FieldAdSets, constants.EnvMetaAdSetsEnabled)
	}
	var sets []meta.AdSetInput
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&sets); err != nil {
		// The decoder's text can quote the caller, so the shape is stated instead.
		return nil, metaAdSetsInvalid("must be a list of objects of name (string), budget (number), geoTargets (string list) and targeting (as metaConfig.targeting), with no other field")
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, metaAdSetsInvalid("must be one list")
	}
	if len(sets) == 0 {
		return nil, metaAdSetsInvalid("is empty; send %d to %d ad sets, or omit it for one", meta.MinAdSets, meta.MaxAdSets)
	}
	fields, keys := metaConfigFields(config)
	for _, k := range keys {
		for _, name := range []string{"budget", "geoTargets", "targeting"} {
			if name == "budget" && campaignBudget {
				continue
			}
			if strings.EqualFold(k, name) && !metaRawAbsent(name, fields[k]) {
				return nil, domain.WrapPreflightRefusal(fmt.Errorf("%w: metaConfig.%s: cannot be combined with adSets; set it on each entry instead", domain.ErrCreateConfigInvalid, name))
			}
		}
	}
	return sets, nil
}

// metaRawAbsent reports a raw value of the campaign-level field name that says it was not sent: null, 0
// for budget, an empty list for geoTargets.
func metaRawAbsent(name string, raw json.RawMessage) bool {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return false
	}
	switch t := v.(type) {
	case nil:
		return true
	case float64:
		return name == "budget" && t == 0
	case []any:
		return name == "geoTargets" && len(t) == 0
	}
	return false
}

// metaAdSetChecks is what the checks of one entry need besides the entry. PreflightCreate decodes these
// on their own, Dispatch reads them from the config.
type metaAdSetChecks struct {
	dynamicCreative               *meta.DynamicCreative
	categories, categoryCountries []string
	costCap                       *float64
	adSchedule                    *meta.AdSchedule
	manualBid                     bool
}

// checkMetaAdSets applies the rules of the list, then the campaign-level checks to every entry.
func checkMetaAdSets(cfg metaConfig, o metaAdSetChecks) error {
	if len(cfg.AdSets) == 0 {
		return nil
	}
	sets, err := meta.NormalizeAdSets(meta.CampaignInput{
		AdSets: cfg.AdSets, Budget: cfg.Budget, GeoTargets: cfg.GeoTargets, Targeting: cfg.Targeting,
		Format: cfg.Format, DynamicCreative: o.dynamicCreative, CampaignBudget: cfg.CampaignBudget,
	})
	if err != nil {
		return err
	}
	for i, s := range sets {
		view := cfg
		view.Budget, view.GeoTargets, view.Targeting, view.AdSets = s.Budget, s.GeoTargets, s.Targeting, nil
		for _, check := range []func() error{
			func() error { return checkMetaPublishIdentity(view) },
			func() error { return checkMetaTargeting(s.Targeting, cfg.Placements, cfg.Objective) },
			func() error { return checkMetaSpecialAdCategories(o.categories, o.categoryCountries, s.Targeting) },
			func() error { return checkMetaCostCap(view, o.costCap, o.adSchedule, o.manualBid) },
		} {
			if err := check(); err != nil {
				return meta.AdSetEntryError(i+1, err)
			}
		}
	}
	return nil
}

// metaRowBudget is the budget recorded on the campaign row: the campaign's own (#1205), the ad set's, or
// the sum of several.
func metaRowBudget(cfg metaConfig) float64 {
	if len(cfg.AdSets) == 0 || cfg.CampaignBudget {
		return cfg.Budget
	}
	sum := 0.0
	for _, s := range cfg.AdSets {
		sum += s.Budget
	}
	return math.Round(sum*100) / 100
}

// metaSnapshotAdSets is the stored copy of adSets, its free text redacted as metaSnapshotConfig does.
func metaSnapshotAdSets(sets []meta.AdSetInput) []meta.AdSetInput {
	if sets == nil {
		return nil
	}
	out := make([]meta.AdSetInput, len(sets))
	copy(out, sets)
	for i := range out {
		out[i].Name = sanitizeSnapshotText(sets[i].Name)
		out[i].GeoTargets = sanitizeSnapshotTexts(sets[i].GeoTargets)
	}
	return out
}

// metaSeveralAdSets reports a campaign created with several ad sets, by its result or, when the create
// failed before the first one, by its stored config.
func metaSeveralAdSets(campaign *model.Campaign) bool {
	if campaign == nil || metaAdSetID(campaign) != "" {
		return false
	}
	if model.MetaHasSeveralAdSets(campaign.Result) {
		return true
	}
	var snap struct {
		AdSets []json.RawMessage `json:"adSets"`
	}
	return json.Unmarshal(campaign.ConfigSnapshot, &snap) == nil && len(snap.AdSets) > 0
}

// metaSeveralAdSetsReason is the 409 sentence of an edit that does not say which ad set it is for.
const metaSeveralAdSetsReason = "this campaign has several ad sets, and this change does not say which one it is for; send its ad_set_id (list-meta-ad-sets gives them)"

// metaHeldAdsOutside is the ads on record as deliberately paused, without those the create recorded in one
// of adSetIDs. An ad with no recorded ad set (added in Ads Manager) stays in the list.
func metaHeldAdsOutside(campaign *model.Campaign, adSetIDs []string) []string {
	held := model.MetaUserPausedAdIDs(campaign.Result)
	var result meta.CampaignResult
	if len(held) == 0 || len(adSetIDs) == 0 || json.Unmarshal(campaign.Result, &result) != nil {
		return held
	}
	return slices.DeleteFunc(held, func(id string) bool {
		return slices.ContainsFunc(result.Ads, func(ad meta.AdResult) bool {
			return ad.AdID == id && slices.Contains(adSetIDs, ad.AdSetID)
		})
	})
}

// toggleSeveralAdSets is ToggleStatus for a campaign with several ad sets. On ACTIVATE every deliberate
// pause on record, of an ad set or an ad, is read from Meta first and must really be paused. A held ad
// set deleted or archived on Meta is left out, ads included, so it cannot stop the others. The client
// then lists the ads of every other ad set before its first write.
func (d *MetaDispatcher) toggleSeveralAdSets(ctx context.Context, client *meta.Client, res *resolved, campaign *model.Campaign, metaStatus string) error {
	ids := model.MetaRecordedAdSetIDs(campaign.Result)
	if metaStatus != meta.StatusActive {
		return metaToggleError(client.UpdateAdSetsStatus(ctx, campaign.PlatformCampaignID, ids, metaStatus, nil, nil))
	}
	account := metaHeldAccount(res, campaign)
	var live, heldAdSets, goneAdSets []string
	for _, id := range ids {
		if !model.MetaAdSetHeldPaused(campaign.Result, id) {
			live = append(live, id)
			continue
		}
		gone, err := verifyMetaHeldAdSetPaused(ctx, client, campaign, id, account)
		if err != nil {
			return err
		}
		if gone {
			goneAdSets = append(goneAdSets, id)
			continue
		}
		live = append(live, id)
		heldAdSets = append(heldAdSets, id)
	}
	heldAds := metaHeldAdsOutside(campaign, goneAdSets)
	if err := verifyMetaHeldAdsPaused(ctx, client, campaign, ids, account, heldAds); err != nil {
		return err
	}
	if len(heldAdSets) > 0 || len(heldAds) > 0 {
		slog.InfoContext(ctx, "meta campaign activate leaves its deliberately paused ad sets and ads paused",
			"platform_campaign_id", campaign.PlatformCampaignID, "held_ad_sets", heldAdSets, "held_ads", len(heldAds))
	}
	return metaToggleError(client.UpdateAdSetsStatus(ctx, campaign.PlatformCampaignID, live, metaStatus, heldAdSets, heldAds))
}
