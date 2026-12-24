// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// AttributionSetting is metaConfig.attributionSetting (#964): the attribution window Meta uses to
// count, and optimise for, the conversions of a conversions-objective ad set, sent as the ad set's
// `attribution_spec` (`[{"event_type":"CLICK_THROUGH","window_days":…}, …]`, Ad Set reference,
// Marketing API v25.0: event_type CLICK_THROUGH, VIEW_THROUGH or ENGAGED_VIDEO_VIEW). Absent keeps
// Meta's default window. It is refused on every objective but conversions rather than sent and ignored
// or refused by Meta after the campaign exists. That includes a website leads campaign (#1134): its
// ad set optimises for a pixel event too, but Meta's reference says the supported windows differ by
// objective, and which ones OUTCOME_LEADS takes was not found there.
type AttributionSetting struct {
	// ClickThroughDays is the click-through window: 1 or 7. Required.
	ClickThroughDays int `json:"clickThroughDays"`
	// ViewThroughDays is the view-through window: 0 (none) or 1.
	ViewThroughDays int `json:"viewThroughDays"`
	// EngagedViewDays is the engaged-view (video) window: 0 (none) or 1, and 1 only with a 1-day
	// view-through window, the combinations Ads Manager offers.
	EngagedViewDays int `json:"engagedViewDays"`
}

// Attribution event types, Meta's attribution_spec event_type values.
const (
	AttributionClickThrough = "CLICK_THROUGH"
	AttributionViewThrough  = "VIEW_THROUGH"
	AttributionEngagedView  = "ENGAGED_VIDEO_VIEW"
)

// NormalizeAttributionSetting refuses an attribution setting the create cannot send: one on an
// objective (as CreateCampaign reads it, empty meaning traffic) other than conversions, a
// click-through window other than 1 or 7 days (a missing one reads as 0 and is refused too), a
// view-through or engaged-view window other than 0 or 1 day, or an engaged-view window without a
// view-through one. A nil setting is Meta's default. Every refusal is a domain.PreflightRefusal
// wrapping domain.ErrCreateConfigInvalid.
func NormalizeAttributionSetting(objective string, a *AttributionSetting) error {
	if a == nil {
		return nil
	}
	if obj := defaultObjective(strings.ToLower(strings.TrimSpace(objective))); obj != "conversions" {
		return creativeOptionInvalid("attributionSetting", "applies only to the conversions objective, whose ad set optimizes for a pixel event (objective is %s); omit it", domain.CallerValue(obj))
	}
	if a.ClickThroughDays != 1 && a.ClickThroughDays != 7 {
		return creativeOptionInvalid("attributionSetting", "clickThroughDays %d is not allowed; Meta accepts 1 or 7", a.ClickThroughDays)
	}
	if a.ViewThroughDays != 0 && a.ViewThroughDays != 1 {
		return creativeOptionInvalid("attributionSetting", "viewThroughDays %d is not allowed; use 0 (none) or 1", a.ViewThroughDays)
	}
	if a.EngagedViewDays != 0 && a.EngagedViewDays != 1 {
		return creativeOptionInvalid("attributionSetting", "engagedViewDays %d is not allowed; use 0 (none) or 1", a.EngagedViewDays)
	}
	if a.EngagedViewDays == 1 && a.ViewThroughDays != 1 {
		return creativeOptionInvalid("attributionSetting", "engagedViewDays 1 needs viewThroughDays 1")
	}
	return nil
}

// attributionSpec is the ad set's attribution_spec for a setting NormalizeAttributionSetting
// accepted: the click-through window, then the view-through and engaged-view windows when set.
func attributionSpec(a *AttributionSetting) []map[string]any {
	spec := []map[string]any{{"event_type": AttributionClickThrough, "window_days": a.ClickThroughDays}}
	if a.ViewThroughDays > 0 {
		spec = append(spec, map[string]any{"event_type": AttributionViewThrough, "window_days": a.ViewThroughDays})
	}
	if a.EngagedViewDays > 0 {
		spec = append(spec, map[string]any{"event_type": AttributionEngagedView, "window_days": a.EngagedViewDays})
	}
	return spec
}
