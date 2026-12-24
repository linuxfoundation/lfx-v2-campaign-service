// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"errors"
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
		// C14 (#1100): IP and mobile app category exclusions.
		ExcludedIPAddresses         json.RawMessage `json:"excludedIpAddresses"`
		ExcludedMobileAppCategories json.RawMessage `json:"excludedMobileAppCategories"`
		CombinedAudiences           json.RawMessage `json:"combinedAudiences"`
		DisplayAdGroups             json.RawMessage `json:"displayAdGroups"`
		DisplayCreative             json.RawMessage `json:"displayCreative"`
		// C11 (#1085): Performance Max URL exclusions.
		PMaxURLExclusions json.RawMessage `json:"performanceMaxUrlExclusions"`
		// C11 part 2 (#1092): the Performance Max page feed.
		PMaxPageFeed json.RawMessage `json:"performanceMaxPageFeed"`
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
	// C14 (#1100): either exclusion list must be a list, and a non-empty one is refused while
	// its gate is off, whatever its entries hold and on any channel.
	for _, g := range []struct {
		field, env string
		raw        json.RawMessage
		on         func() bool
	}{
		{"excludedIpAddresses", constants.EnvGoogleAdsIPExclusionsEnabled, gated.ExcludedIPAddresses, googleAdsIPExclusionsEnabled},
		{"excludedMobileAppCategories", constants.EnvGoogleAdsAppCategoryExclusionsEnabled, gated.ExcludedMobileAppCategories, googleAdsAppCategoryExclusionsEnabled},
	} {
		if err := googleAdsPreflightListShape(g.field, "strings", g.raw); err != nil {
			return err
		}
		var list []json.RawMessage
		if json.Unmarshal(g.raw, &list) == nil && len(list) > 0 && !g.on() {
			return googleAdsCreateConfigDisabled(g.field+" is", g.env, g.field)
		}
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
	// C11 part 2 (#1092): a performanceMaxPageFeed whose pages are not a list of objects is
	// refused for its shape, and any non-empty pages list while the gate is off.
	if err := googleAdsPreflightPageFeed(gated.PMaxPageFeed); err != nil {
		return err
	}
	// Then the feed exactly as Dispatch decodes it: a duplicate key in another case
	// ("Pages" beside "pages", or two performanceMaxPageFeed spellings) is read by the raw checks
	// above as its last value only, while the typed decode also fails on an earlier one of the
	// wrong type. Only a type error on this field's own path counts: a non-object config or
	// googleAdsConfig fails the decode too, and is not this field's to name (Dispatch reports it).
	var typed struct {
		PerformanceMaxPageFeed *googleAdsPageFeedConfig `json:"performanceMaxPageFeed"`
	}
	var typeErr *json.UnmarshalTypeError
	if err := unmarshalPlatformConfig(config, "googleAdsConfig", &typed); errors.As(err, &typeErr) &&
		// Field spells the key as the input did, so the match ignores case as the decode does.
		strings.HasPrefix(strings.ToLower(typeErr.Field), "performancemaxpagefeed") {
		return domain.WrapPreflightRefusal(fmt.Errorf(
			"%w: google-ads: googleAdsConfig.performanceMaxPageFeed must be an object with a pages list of %s",
			domain.ErrCreateConfigInvalid, pageFeedEntries))
	}
	if typed.PerformanceMaxPageFeed != nil && len(typed.PerformanceMaxPageFeed.Pages) > 0 && !googleAdsPMaxPageFeedsEnabled() {
		return googleAdsCreateConfigDisabled("performanceMaxPageFeed is",
			constants.EnvGoogleAdsPMaxPageFeedsEnabled, "performanceMaxPageFeed")
	}
	return domain.ErrPreflightNotApplicable
}

// googleAdsPreflightDisplayOptionsSet names, as googleAdsDisplayCreativeOptionsSet does, the raw
// Display creatives that carry a C13 option. A key counts as set when it is present with any
// value but null, "" or [], so a value of the wrong type is refused by the gate too rather than
// slipping past it. Each group is decoded on its own, so one malformed entry does not hide
// another's options.
func googleAdsPreflightDisplayOptionsSet(campaign, groups json.RawMessage) []string {
	// displayOptionValueSet decodes the value rather than matching its text, so `[ ]` and `""`
	// read as unset exactly as Dispatch's decode does; anything else, a wrong type included, is set.
	displayOptionValueSet := func(v json.RawMessage) bool {
		if len(v) == 0 {
			return false
		}
		var x any
		if json.Unmarshal(v, &x) != nil {
			return true
		}
		switch t := x.(type) {
		case nil:
			return false
		case string:
			return t != ""
		case []any:
			return len(t) > 0
		}
		return true
	}
	optionsIn := func(raw json.RawMessage) bool {
		var c struct {
			YouTubeVideoIDs    json.RawMessage `json:"youtubeVideoIds"`
			MainColor          json.RawMessage `json:"mainColor"`
			AccentColor        json.RawMessage `json:"accentColor"`
			AllowFlexibleColor json.RawMessage `json:"allowFlexibleColor"`
			FormatSetting      json.RawMessage `json:"formatSetting"`
		}
		// Dispatch's typed decode too: it folds case-variant duplicate keys into one field, where a
		// later null leaves an earlier value standing, so what it would send must count as set.
		var typed googleAdsDisplayCreativeConfig
		if json.Unmarshal(raw, &typed) == nil && typed.optionsSet() {
			return true
		}
		if json.Unmarshal(raw, &c) != nil {
			return false
		}
		for _, v := range []json.RawMessage{c.YouTubeVideoIDs, c.MainColor, c.AccentColor, c.AllowFlexibleColor, c.FormatSetting} {
			if displayOptionValueSet(v) {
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

// pageFeedEntries names what a performanceMaxPageFeed.pages entry is, for the shape refusals.
const pageFeedEntries = "objects with a url and optional labels"

// googleAdsPreflightPageFeed is PreflightCreate's check of performanceMaxPageFeed (C11): absent
// or null passes; anything but an object with a pages list of objects is refused for its shape;
// a non-empty pages list is refused while GOOGLE_ADS_PMAX_PAGE_FEEDS_ENABLED is off.
func googleAdsPreflightPageFeed(raw json.RawMessage) error {
	if len(raw) == 0 || isJSONNull(raw) {
		return nil
	}
	var feed map[string]json.RawMessage
	if json.Unmarshal(raw, &feed) != nil || feed == nil {
		return domain.WrapPreflightRefusal(fmt.Errorf(
			"%w: google-ads: googleAdsConfig.performanceMaxPageFeed must be an object with a pages list", domain.ErrCreateConfigInvalid))
	}
	// A struct decode, not feed["pages"]: Dispatch's decoder matches the key case-insensitively,
	// so a "Pages" list must meet the same shape checks and gate here.
	var shaped struct {
		Pages json.RawMessage `json:"pages"`
	}
	_ = json.Unmarshal(raw, &shaped)
	pages := shaped.Pages
	if err := googleAdsPreflightListShape("performanceMaxPageFeed.pages", pageFeedEntries, pages); err != nil {
		return err
	}
	if err := googleAdsPreflightObjectEntries("performanceMaxPageFeed.pages", pageFeedEntries, pages); err != nil {
		return err
	}
	var list []json.RawMessage
	if json.Unmarshal(pages, &list) == nil && len(list) > 0 && !googleAdsPMaxPageFeedsEnabled() {
		return googleAdsCreateConfigDisabled("performanceMaxPageFeed is",
			constants.EnvGoogleAdsPMaxPageFeedsEnabled, "performanceMaxPageFeed")
	}
	return nil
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
