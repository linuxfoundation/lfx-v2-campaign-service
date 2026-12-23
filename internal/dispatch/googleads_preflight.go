// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// googleAdsCreateConfigDisabled is the synchronous (HTTP 400) form of googleAdsInputDisabled:
// the same sentence, wrapped in domain.ErrCreateConfigInvalid so the create endpoint refuses
// before any job exists. Subject, env and fields are fixed strings, never caller values.
func googleAdsCreateConfigDisabled(subject, env, fields string) error {
	return domain.WrapPreflightRefusal(fmt.Errorf(
		"%w: google-ads: %s disabled on this deployment (%s is not \"true\"); omit %s; "+
			"or ask an operator to set %s to \"true\"",
		domain.ErrCreateConfigInvalid, subject, env, fields, env))
}

// PreflightCreate implements service.CreatePreflighter: it refuses, before the create job
// exists, a googleAdsConfig that sets an input its deployment gate keeps off, so the caller
// gets a 400 instead of a 202 and a failed job. It never calls Google; every other outcome is
// ErrPreflightNotApplicable. Only the gated keys are decoded, so an unrelated wrong-typed field
// cannot let a gated input through; a config that does not decode is otherwise left to
// Dispatch. Dispatch keeps the same gates as a backstop.
func (d *GoogleAdsDispatcher) PreflightCreate(_ context.Context, _ string, _ model.Provider, config json.RawMessage) error {
	// Only the gated keys, each as raw JSON: a full googleAdsConfig decode stops at the first
	// field it cannot take (a demandGenAdGroups marketingImages entry of the wrong type), which
	// would leave a gated list after it unread and let it through to a 202 (#967 review).
	var gated struct {
		DemandGenChannels     json.RawMessage `json:"demandGenChannels"`
		ExcludedContentLabels json.RawMessage `json:"excludedContentLabels"`
		CombinedAudiences     json.RawMessage `json:"combinedAudiences"`
		DisplayAdGroups       json.RawMessage `json:"displayAdGroups"`
		DisplayCreative       json.RawMessage `json:"displayCreative"`
		// C11 (#1085): Performance Max URL exclusions.
		PMaxURLExclusions json.RawMessage `json:"performanceMaxUrlExclusions"`
	}
	_ = unmarshalPlatformConfig(config, "googleAdsConfig", &gated)
	// A gated list that is not a JSON array at all (a string, an object, a number) is the wrong
	// shape whatever the gate says, and Dispatch's decode would fail it into a generic job error.
	// Say so here, synchronously, instead of the gate's "disabled" message (#971). null is absent,
	// as Dispatch reads it.
	if err := googleAdsPreflightListShape("demandGenChannels", "strings", gated.DemandGenChannels); err != nil {
		return err
	}
	if err := googleAdsPreflightListShape("excludedContentLabels", "strings", gated.ExcludedContentLabels); err != nil {
		return err
	}
	// G14: any demandGenChannels list at all, `[]` included, whatever its entries hold and on
	// any channel.
	var channels []json.RawMessage
	if json.Unmarshal(gated.DemandGenChannels, &channels) == nil && channels != nil &&
		!googleAdsDemandGenChannelsEnabled() {
		return googleAdsCreateConfigDisabled("demandGenChannels is",
			constants.EnvGoogleAdsDemandGenChannelsEnabled, "demandGenChannels")
	}
	// G15: any non-empty excludedContentLabels list, whatever its entries hold and on any
	// channel.
	var labels []json.RawMessage
	if json.Unmarshal(gated.ExcludedContentLabels, &labels) == nil && len(labels) > 0 &&
		!googleAdsContentSuitabilityEnabled() {
		return googleAdsCreateConfigDisabled("excludedContentLabels is",
			constants.EnvGoogleAdsContentSuitabilityEnabled, "excludedContentLabels")
	}
	// #972: any non-empty combinedAudiences list, campaign-level or on a displayAdGroups entry,
	// whatever its entries hold and on any channel. A value of the wrong type is left to
	// Dispatch's decode.
	if !googleAdsCombinedAudiencesEnabled() {
		if set := googleAdsPreflightCombinedAudiencesSet(gated.CombinedAudiences, gated.DisplayAdGroups); len(set) > 0 {
			fields := strings.Join(set, ", ")
			return googleAdsCreateConfigDisabled("Display combined audience targeting ("+fields+") is",
				constants.EnvGoogleAdsCombinedAudiencesEnabled, fields)
		}
	}
	// C13 (#1096): any video, colour, flexibility or format option on any Display creative.
	if !googleAdsDisplayCreativeOptionsEnabled() {
		if set := googleAdsPreflightDisplayOptionsSet(gated.DisplayCreative, gated.DisplayAdGroups); len(set) > 0 {
			fields := strings.Join(set, ", ")
			return googleAdsCreateConfigDisabled("youtubeVideoIds, mainColor, accentColor, allowFlexibleColor and formatSetting ("+fields+") are",
				constants.EnvGoogleAdsDisplayCreativeOptionsEnabled, "them")
		}
	}
	// C11 (#1085): a performanceMaxUrlExclusions value that is not a list is refused for its
	// shape (#971), and any non-empty list while the gate is off, whatever its entries hold and
	// on any channel.
	if err := googleAdsPreflightListShape("performanceMaxUrlExclusions", urlExclusionEntries, gated.PMaxURLExclusions); err != nil {
		return err
	}
	// Each entry must be an object too: a list of strings passes the list check but fails
	// Dispatch's decode after the job exists, which this 400 is here to prevent.
	if err := googleAdsPreflightObjectEntries("performanceMaxUrlExclusions", urlExclusionEntries, gated.PMaxURLExclusions); err != nil {
		return err
	}
	var urlExclusions []json.RawMessage
	if json.Unmarshal(gated.PMaxURLExclusions, &urlExclusions) == nil && len(urlExclusions) > 0 &&
		!googleAdsPMaxURLExclusionsEnabled() {
		return googleAdsCreateConfigDisabled("performanceMaxUrlExclusions is",
			constants.EnvGoogleAdsPMaxURLExclusionsEnabled, "performanceMaxUrlExclusions")
	}
	return domain.ErrPreflightNotApplicable
}

// googleAdsPreflightDisplayOptionsSet names, as googleAdsDisplayCreativeOptionsSet does, the raw
// Display creatives that carry a C13 option. A key counts as set when it is present with any
// value but null, "" or [], so a value of the wrong type is refused by the gate too rather than
// slipping past it. Each group is decoded on its own, so one malformed entry does not hide
// another's options.
func googleAdsPreflightDisplayOptionsSet(campaign, groups json.RawMessage) []string {
	optionsIn := func(raw json.RawMessage) bool {
		var c struct {
			YouTubeVideoIDs    json.RawMessage `json:"youtubeVideoIds"`
			MainColor          json.RawMessage `json:"mainColor"`
			AccentColor        json.RawMessage `json:"accentColor"`
			AllowFlexibleColor json.RawMessage `json:"allowFlexibleColor"`
			FormatSetting      json.RawMessage `json:"formatSetting"`
		}
		if json.Unmarshal(raw, &c) != nil {
			return false
		}
		for _, v := range []json.RawMessage{c.YouTubeVideoIDs, c.MainColor, c.AccentColor, c.AllowFlexibleColor, c.FormatSetting} {
			if t := strings.TrimSpace(string(v)); t != "" && t != "null" && t != `""` && t != "[]" {
				return true
			}
		}
		return false
	}
	var set []string
	if optionsIn(campaign) {
		set = append(set, "displayCreative")
	}
	var entries []json.RawMessage
	if json.Unmarshal(groups, &entries) != nil {
		return set
	}
	for i, raw := range entries {
		var g struct {
			Creative json.RawMessage `json:"creative"`
		}
		if json.Unmarshal(raw, &g) == nil && optionsIn(g.Creative) {
			set = append(set, "displayAdGroups entry "+strconv.Itoa(i+1)+" creative")
		}
	}
	return set
}

// googleAdsPreflightListShape refuses, as a 400 before any job exists, a present, non-null
// googleAdsConfig list field whose raw value is not a JSON array. Absent and null pass, and so
// does any array: its entries are left to the gate and to Dispatch. field is a fixed string,
// never a caller value, and the value itself is never echoed.
func googleAdsPreflightListShape(field, entries string, raw json.RawMessage) error {
	if len(raw) == 0 || isJSONNull(raw) {
		return nil
	}
	var list []json.RawMessage
	if json.Unmarshal(raw, &list) == nil {
		return nil
	}
	return domain.WrapPreflightRefusal(fmt.Errorf(
		"%w: google-ads: googleAdsConfig.%s must be a list of %s", domain.ErrCreateConfigInvalid, field, entries))
}

// urlExclusionEntries names what a performanceMaxUrlExclusions entry is, for the shape refusals.
const urlExclusionEntries = "objects with a url and an optional match"

// googleAdsPreflightObjectEntries refuses, as a 400 before any job exists, a list field any of
// whose entries is not a JSON object. A value that is not a list is the list check's to refuse.
// field and entries are fixed strings, never caller values, and no entry is echoed.
func googleAdsPreflightObjectEntries(field, entries string, raw json.RawMessage) error {
	var list []json.RawMessage
	if json.Unmarshal(raw, &list) != nil {
		return nil
	}
	for _, e := range list {
		var obj map[string]json.RawMessage
		if json.Unmarshal(e, &obj) != nil || obj == nil {
			return domain.WrapPreflightRefusal(fmt.Errorf(
				"%w: google-ads: googleAdsConfig.%s must be a list of %s", domain.ErrCreateConfigInvalid, field, entries))
		}
	}
	return nil
}

// googleAdsPreflightCombinedAudiencesSet names the non-empty combinedAudiences lists in the raw
// campaign-level value and the raw displayAdGroups list, as googleAdsCombinedAudienceFieldsSet
// names them. Each group is decoded on its own, so one malformed entry does not hide another's
// list.
func googleAdsPreflightCombinedAudiencesSet(campaign, groups json.RawMessage) []string {
	var set []string
	var list []json.RawMessage
	if json.Unmarshal(campaign, &list) == nil && len(list) > 0 {
		set = append(set, "combinedAudiences")
	}
	var entries []json.RawMessage
	if json.Unmarshal(groups, &entries) != nil {
		return set
	}
	for i, raw := range entries {
		var g struct {
			CombinedAudiences json.RawMessage `json:"combinedAudiences"`
		}
		if json.Unmarshal(raw, &g) != nil {
			continue
		}
		var l []json.RawMessage
		if json.Unmarshal(g.CombinedAudiences, &l) == nil && len(l) > 0 {
			set = append(set, "displayAdGroups entry "+strconv.Itoa(i+1)+" combinedAudiences")
		}
	}
	return set
}
