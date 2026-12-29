// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"strings"

	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/linkedin"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// MarketingOpsChecker answers whether a user holds global_marketing_ops on a project. A false
// result is a definite denial; an error means no answer could be obtained. Implemented by
// internal/infrastructure/accesscheck.Checker.
type MarketingOpsChecker interface {
	IsGlobalMarketingOps(ctx context.Context, projectSlug, username string) (bool, error)
}

// SetMarketingOpsChecker injects the checker; the container calls it. Nil (no NATS configured)
// leaves the gated inputs (GoogleAdsMarketingOpsInputs) refused with 503, never admitted.
func (s *BriefService) SetMarketingOpsChecker(c MarketingOpsChecker) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.marketingOps = c
}

func (s *BriefService) marketingOpsChecker() MarketingOpsChecker {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.marketingOps
}

// GoogleAdsMarketingOpsInputs names, in config order, the googleAdsConfig inputs this config
// sets that name an EXISTING audience, user list, custom segment, shared negative keyword list or
// conversion action on the connected Google Ads account, which every foundation shares, so that
// only global_marketing_ops may send them:
//
//   - demandGenAudience and each demandGenAdGroups entry's audience (#459, #460);
//   - the Display audience lists (#462, #475, #972): audienceSegments, customAudiences,
//     customAffinities, excludedAudienceSegments and combinedAudiences, on the campaign and on
//     each displayAdGroups entry;
//   - performanceMaxAudienceSignal (#461);
//   - sharedNegativeKeywordLists (#477);
//   - demandGenDemographics.audienceSegments (#498) and demandGenDemographics.customAudiences
//     (#516), existing user lists and custom audiences put in the demographic Audience
//     (demographics without them are not gated), and the same two lists in each
//     demandGenAdGroups entry's own demographics (#518);
//   - conversionActions (#436), on every channel: existing conversion actions, and the
//     account-level custom conversion goal the client creates or reuses for them;
//   - audienceSegments on Search, at the campaign level and on each adGroups entry. Search
//     attaches them as observation-only user-list criteria and they predate every deployment
//     flag, but they still name the shared account's user lists;
//   - campaignAudienceSegments (#513), the same user lists observed at the Search campaign level;
//   - excludedAudienceSegments on Search (#762), user lists excluded at the Search campaign
//     level, which no deployment flag gates.
//
// dispatch's TestEveryGoogleAdsConfigFieldIsClassifiedForTheMarketingOpsGate requires every
// googleAdsConfig field to be classified as gated or not.
//
// Group entries are named by 1-based position ("displayAdGroups entry 2 customAudiences").
// Every name is service-derived, so a message built from them carries no caller value.
//
// Any non-empty value or list counts, whitespace included and whatever its entries hold, on any
// channel, exactly as the dispatcher's deployment gates count them (googleAdsDisplayAudiencesEnabled
// and its siblings), so the two cannot disagree about whether a request carries one; the
// campaign-level audienceSegments and excludedAudienceSegments count on every channel, a superset
// of the Display gate. It
// decodes the envelope the way the dispatcher's unmarshalPlatformConfig does (exact envelope key,
// then encoding/json into the same field names and types), and dispatch's tests pin the
// agreement with the dispatcher's gates.
//
// A config that fails to decode still reports any input the decoder populated: encoding/json
// skips a mistyped field and decodes the rest. When a gated field itself is mistyped the
// dispatcher's own decode fails on the same type, so the job fails before anything is created
// and nothing is admitted.
func GoogleAdsMarketingOpsInputs(config json.RawMessage) []string {
	if len(config) == 0 {
		return nil
	}
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(config, &envelope); err != nil {
		return nil
	}
	raw, ok := envelope["googleAdsConfig"]
	if !ok || len(raw) == 0 {
		return nil
	}
	type audienceLists struct {
		AudienceSegments         []string `json:"audienceSegments"`
		CustomAudiences          []string `json:"customAudiences"`
		CustomAffinities         []string `json:"customAffinities"`
		ExcludedAudienceSegments []string `json:"excludedAudienceSegments"`
		CombinedAudiences        []string `json:"combinedAudiences"`
	}
	type demographicSegments struct {
		AudienceSegments []string `json:"audienceSegments"`
		CustomAudiences  []string `json:"customAudiences"`
	}
	var cfg struct {
		audienceLists
		DemandGenAudience string `json:"demandGenAudience"`
		DemandGenAdGroups []struct {
			Audience     string               `json:"audience"`
			Demographics *demographicSegments `json:"demographics"`
		} `json:"demandGenAdGroups"`
		AdGroups []struct {
			AudienceSegments []string `json:"audienceSegments"`
		} `json:"adGroups"`
		CampaignAudienceSegments     []string             `json:"campaignAudienceSegments"`
		DisplayAdGroups              []audienceLists      `json:"displayAdGroups"`
		PerformanceMaxAudienceSignal string               `json:"performanceMaxAudienceSignal"`
		SharedNegativeKeywordLists   []string             `json:"sharedNegativeKeywordLists"`
		ConversionActions            []string             `json:"conversionActions"`
		DemandGenDemographics        *demographicSegments `json:"demandGenDemographics"`
	}
	_ = json.Unmarshal(raw, &cfg) // see above: a partial decode is still inspected

	var set []string
	lists := func(prefix string, l audienceLists) {
		for _, f := range []struct {
			name string
			list []string
		}{
			{"audienceSegments", l.AudienceSegments},
			{"customAudiences", l.CustomAudiences},
			{"customAffinities", l.CustomAffinities},
			{"excludedAudienceSegments", l.ExcludedAudienceSegments},
			{"combinedAudiences", l.CombinedAudiences},
		} {
			if len(f.list) > 0 {
				set = append(set, prefix+f.name)
			}
		}
	}
	if cfg.DemandGenAudience != "" {
		set = append(set, "demandGenAudience")
	}
	for i, g := range cfg.DemandGenAdGroups {
		if g.Audience != "" {
			set = append(set, "demandGenAdGroups entry "+strconv.Itoa(i+1)+" audience")
		}
	}
	lists("", cfg.audienceLists)
	for i, g := range cfg.AdGroups {
		if len(g.AudienceSegments) > 0 {
			set = append(set, "adGroups entry "+strconv.Itoa(i+1)+" audienceSegments")
		}
	}
	if len(cfg.CampaignAudienceSegments) > 0 {
		set = append(set, "campaignAudienceSegments")
	}
	for i, g := range cfg.DisplayAdGroups {
		lists("displayAdGroups entry "+strconv.Itoa(i+1)+" ", g)
	}
	if cfg.PerformanceMaxAudienceSignal != "" {
		set = append(set, "performanceMaxAudienceSignal")
	}
	if len(cfg.SharedNegativeKeywordLists) > 0 {
		set = append(set, "sharedNegativeKeywordLists")
	}
	if len(cfg.ConversionActions) > 0 {
		set = append(set, "conversionActions")
	}
	// #498 and #516: the user lists and custom audiences put in the demographic Audience.
	// demandGenDemographics without them is not gated: that Audience is created fresh and holds
	// only Google's demographic brackets, so it names no existing account resource.
	if d := cfg.DemandGenDemographics; d != nil {
		if len(d.AudienceSegments) > 0 {
			set = append(set, "demandGenDemographics.audienceSegments")
		}
		if len(d.CustomAudiences) > 0 {
			set = append(set, "demandGenDemographics.customAudiences")
		}
	}
	// #518: the same lists in each demandGenAdGroups entry's own demographic Audience.
	for i, g := range cfg.DemandGenAdGroups {
		if d := g.Demographics; d != nil {
			prefix := "demandGenAdGroups entry " + strconv.Itoa(i+1) + " demographics."
			if len(d.AudienceSegments) > 0 {
				set = append(set, prefix+"audienceSegments")
			}
			if len(d.CustomAudiences) > 0 {
				set = append(set, prefix+"customAudiences")
			}
		}
	}
	return set
}

// RedditMarketingOpsInputs names, in config order, the redditConfig inputs this config sets that
// name an EXISTING custom audience on the connected Reddit ad account (#549):
// customAudienceIds and excludedCustomAudienceIds. That account is the LF one every foundation
// shares, so only global_marketing_ops may send them, exactly as for the Google inputs above.
//
// Any non-empty list counts, whatever its entries hold, as the dispatcher's own gate
// (dispatch.checkRedditCustomAudiences) counts them. It decodes the envelope the way the
// dispatcher's unmarshalPlatformConfig does (exact envelope key, then encoding/json into the same
// field names and types, so a case variant of a field counts too), and dispatch's
// TestEveryRedditConfigFieldIsClassifiedForTheMarketingOpsGate requires every redditConfig field
// to be classified as gated or not.
func RedditMarketingOpsInputs(config json.RawMessage) []string {
	if len(config) == 0 {
		return nil
	}
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(config, &envelope); err != nil {
		return nil
	}
	raw, ok := envelope["redditConfig"]
	if !ok || len(raw) == 0 {
		return nil
	}
	var cfg struct {
		CustomAudienceIDs         []string `json:"customAudienceIds"`
		ExcludedCustomAudienceIDs []string `json:"excludedCustomAudienceIds"`
	}
	_ = json.Unmarshal(raw, &cfg) // a partial decode is still inspected, as for Google
	var set []string
	if len(cfg.CustomAudienceIDs) > 0 {
		set = append(set, "customAudienceIds")
	}
	if len(cfg.ExcludedCustomAudienceIDs) > 0 {
		set = append(set, "excludedCustomAudienceIds")
	}
	return set
}

// TwitterMarketingOpsInputs names, in config order, the twitterConfig inputs this config sets
// that name an EXISTING custom audience on the connected X ad account (#564 gap 3):
// customAudienceIds and excludedCustomAudienceIds, and an existing web event tag (#564 gap 5):
// primaryWebEventTag, gated as Microsoft's conversionGoalIds and Google's conversionActions are.
// That account is the LF one every foundation shares, so only global_marketing_ops may send them,
// exactly as for the Reddit inputs above.
//
// Any non-empty list counts, whatever its entries hold, as the dispatcher's own gate
// (dispatch.checkTwitterCustomAudiences) counts them; a primaryWebEventTag counts when it is not
// blank, as dispatch.checkTwitterConversionGoal reads a blank tag as unset. It decodes the envelope the way the
// dispatcher's unmarshalPlatformConfig does (exact envelope key, then encoding/json into the same
// field names and types, so a case variant of a field counts too), and dispatch's
// TestEveryTwitterConfigFieldIsClassifiedForTheMarketingOpsGate requires every twitterConfig
// field to be classified as gated or not.
func TwitterMarketingOpsInputs(config json.RawMessage) []string {
	if len(config) == 0 {
		return nil
	}
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(config, &envelope); err != nil {
		return nil
	}
	raw, ok := envelope["twitterConfig"]
	if !ok || len(raw) == 0 {
		return nil
	}
	var cfg struct {
		CustomAudienceIDs         []string `json:"customAudienceIds"`
		ExcludedCustomAudienceIDs []string `json:"excludedCustomAudienceIds"`
		PrimaryWebEventTag        string   `json:"primaryWebEventTag"`
	}
	_ = json.Unmarshal(raw, &cfg) // a partial decode is still inspected, as for Google
	var set []string
	if len(cfg.CustomAudienceIDs) > 0 {
		set = append(set, "customAudienceIds")
	}
	if len(cfg.ExcludedCustomAudienceIDs) > 0 {
		set = append(set, "excludedCustomAudienceIds")
	}
	if strings.TrimSpace(cfg.PrimaryWebEventTag) != "" {
		set = append(set, "primaryWebEventTag")
	}
	return set
}

// MicrosoftMarketingOpsInputs names, in config order, the microsoftConfig inputs this config
// sets that name an EXISTING remarketing list on the connected Microsoft Advertising account
// (#563 gap 4): audienceIds and excludedAudienceIds, and an existing shared negative keyword list
// (#563 gap 9): sharedNegativeKeywordListIds, the same remarketing lists on any adGroups entry
// (#563 gap 12), and an existing conversion goal (#563 gap 7): conversionGoalIds. That account is
// the LF one every foundation shares, so only global_marketing_ops may send them.
// audienceBidAdjustment names no resource
// and is not gated on its own.
//
// Any non-empty list counts, whatever its entries hold, as the dispatcher's own gate
// (dispatch.checkMicrosoftAudiences) counts them. It decodes the envelope the way the
// dispatcher's unmarshalPlatformConfig does, and dispatch's
// TestEveryMicrosoftConfigFieldIsClassifiedForTheMarketingOpsGate requires every
// microsoftConfig field to be classified as gated or not.
func MicrosoftMarketingOpsInputs(config json.RawMessage) []string {
	if len(config) == 0 {
		return nil
	}
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(config, &envelope); err != nil {
		return nil
	}
	raw, ok := envelope["microsoftConfig"]
	if !ok || len(raw) == 0 {
		return nil
	}
	var cfg struct {
		AudienceIDs                  []string `json:"audienceIds"`
		ExcludedAudienceIDs          []string `json:"excludedAudienceIds"`
		SharedNegativeKeywordListIDs []string `json:"sharedNegativeKeywordListIds"`
		ConversionGoalIDs            []string `json:"conversionGoalIds"`
		AdGroups                     []struct {
			AudienceIDs         []string `json:"audienceIds"`
			ExcludedAudienceIDs []string `json:"excludedAudienceIds"`
		} `json:"adGroups"`
	}
	_ = json.Unmarshal(raw, &cfg) // a partial decode is still inspected, as for Google
	var set []string
	if len(cfg.AudienceIDs) > 0 {
		set = append(set, "audienceIds")
	}
	if len(cfg.ExcludedAudienceIDs) > 0 {
		set = append(set, "excludedAudienceIds")
	}
	if len(cfg.SharedNegativeKeywordListIDs) > 0 {
		set = append(set, "sharedNegativeKeywordListIds")
	}
	// The remarketing lists of each microsoftConfig.adGroups entry (#563 gap 12), named by entry
	// as Google's adGroups audienceSegments are.
	for i, g := range cfg.AdGroups {
		if len(g.AudienceIDs) > 0 {
			set = append(set, "adGroups entry "+strconv.Itoa(i+1)+" audienceIds")
		}
		if len(g.ExcludedAudienceIDs) > 0 {
			set = append(set, "adGroups entry "+strconv.Itoa(i+1)+" excludedAudienceIds")
		}
	}
	if len(cfg.ConversionGoalIDs) > 0 {
		set = append(set, "conversionGoalIds")
	}
	return set
}

// microsoftMarketingOpsForbiddenMessage is the 403 sentence for the gated microsoftConfig fields,
// built like marketingOpsForbiddenMessage.
func microsoftMarketingOpsForbiddenMessage(fields []string) string {
	return "microsoftConfig inputs that name a resource on the shared Microsoft Advertising account require " +
		"the global_marketing_ops role on this project: " + strings.Join(fields, ", ")
}

// twitterMarketingOpsForbiddenMessage is the 403 sentence for the gated twitterConfig fields,
// built like marketingOpsForbiddenMessage.
func twitterMarketingOpsForbiddenMessage(fields []string) string {
	return "twitterConfig inputs that name a resource on the shared X ad account require " +
		"the global_marketing_ops role on this project: " + strings.Join(fields, ", ")
}

// redditMarketingOpsForbiddenMessage is the 403 sentence for the gated Reddit fields, built like
// marketingOpsForbiddenMessage.
func redditMarketingOpsForbiddenMessage(fields []string) string {
	return "redditConfig inputs that name a resource on the shared Reddit Ads account require " +
		"the global_marketing_ops role on this project: " + strings.Join(fields, ", ")
}

// marketingOpsForbiddenMessage is the 403 sentence for the gated fields. Service-authored: it
// names the inputs (service-derived, see GoogleAdsMarketingOpsInputs) and the relation, never a
// caller value.
func marketingOpsForbiddenMessage(fields []string) string {
	return "googleAdsConfig inputs that name a resource on the shared Google Ads account require " +
		"the global_marketing_ops role on this project: " + strings.Join(fields, ", ")
}

// MetaMarketingOpsInputs names, in config order, the metaConfig inputs this config sets that name
// an EXISTING resource of the shared LF Meta connection (#550): leadFormId (an Instant Form of the
// connection's Page, which for a project without its own connection is the shared LF Page holding
// every foundation's forms), targeting.customAudiences, targeting.excludedCustomAudiences (at
// the campaign level and in every adSets entry, #1161) and brandSafety.excludedPublisherListIds (Publisher Block Lists of the ad account, #835), and pixelId
// on a website leads campaign (#1134: the leads objective with a conversionEvent or a
// customConversionId), as its picker list-meta-pixels is. pixelId on the conversions objective is gated only
// while META_CONVERSIONS_PIXEL_ROLE_ENABLED is exactly "true" (#1171): it predates this gate, and that
// objective needs a pixel or a custom conversion, so the flag closes it to everyone without the role.
// customConversionId (#1139), a custom conversion of the ad account, is
// gated on every objective. That ad account and Page are shared by every foundation, as the Google Ads account is, so only
// global_marketing_ops may send them; list-meta-lead-forms, the form picker, is gated the same way.
// Age, gender and advantageAudience name no account resource and are not gated.
//
// boostPost (#1136) is not gated, as LinkedIn's is not, although the Page can be the shared LF one. Every
// caller of this create may already publish ads of any copy as that Page. The client refuses, before
// anything is created, a post that is not published there, so naming one reaches only what is public.
//
// boostInstagramMedia (#1202) is gated. The client checks the post against instagramUserId, which the same
// request sends, so nothing ties the post to the caller's project, and on the shared connection it could be
// another foundation's.
//
// partnerPageId and partnerInstagramUserId (#1224) are gated: they put another organization's name on the ad,
// and Meta may ask it for permission, in the name of the shared Page. add-meta-ad on such a campaign needs the role too.
//
// leadFormId, customConversionId, boostInstagramMedia, the partner ids, and pixelId where it is gated, count when they hold any value but
// null or "" (whitespace included, a number included), so a malformed id is still gated rather than passed to the 400 check first.
//
// Any non-empty list counts, whatever its entries hold, exactly as GoogleAdsMarketingOpsInputs
// counts, and the envelope is decoded the way the dispatcher's unmarshalPlatformConfig decodes it.
// dispatch's TestEveryMetaTargetingFieldIsClassifiedForTheMarketingOpsGate requires every
// metaConfig.targeting field to be classified as gated or not.
func MetaMarketingOpsInputs(config json.RawMessage) []string {
	if len(config) == 0 {
		return nil
	}
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(config, &envelope); err != nil {
		return nil
	}
	raw, ok := envelope["metaConfig"]
	if !ok || len(raw) == 0 {
		return nil
	}
	var cfg struct {
		LeadFormID         json.RawMessage `json:"leadFormId"`
		PixelID            json.RawMessage `json:"pixelId"`
		CustomConversionID json.RawMessage `json:"customConversionId"`
		BoostInstagram     json.RawMessage `json:"boostInstagramMedia"`
		PartnerPage        json.RawMessage `json:"partnerPageId"`
		PartnerInstagram   json.RawMessage `json:"partnerInstagramUserId"`
		Targeting          *struct {
			CustomAudiences         []string `json:"customAudiences"`
			ExcludedCustomAudiences []string `json:"excludedCustomAudiences"`
		} `json:"targeting"`
		BrandSafety *struct {
			ExcludedPublisherListIDs []string `json:"excludedPublisherListIds"`
		} `json:"brandSafety"`
		AdSets json.RawMessage `json:"adSets"`
	}
	_ = json.Unmarshal(raw, &cfg) // a partial decode is still inspected, as for Google
	// Decoded from its raw value, as the dispatcher does: a repeated key would otherwise leave parts of
	// the earlier list in the later one.
	var adSets []struct {
		Targeting *struct {
			CustomAudiences         []string `json:"customAudiences"`
			ExcludedCustomAudiences []string `json:"excludedCustomAudiences"`
		} `json:"targeting"`
	}
	_ = json.Unmarshal(cfg.AdSets, &adSets)
	// The dispatcher decodes these ids into strings, where a later `null` under a case variant
	// of the key leaves an earlier value in place while the RawMessage above ends as null. Decode them
	// the dispatcher's way too, so that pair is still gated.
	var asDispatched struct {
		Objective          string `json:"objective"`
		ConversionEvent    string `json:"conversionEvent"`
		LeadFormID         string `json:"leadFormId"`
		PixelID            string `json:"pixelId"`
		CustomConversionID string `json:"customConversionId"`
		BoostInstagram     string `json:"boostInstagramMedia"`
		PartnerPage        string `json:"partnerPageId"`
		PartnerInstagram   string `json:"partnerInstagramUserId"`
	}
	_ = json.Unmarshal(raw, &asDispatched)
	var set []string
	if metaIDSet(cfg.LeadFormID, asDispatched.LeadFormID) {
		set = append(set, "leadFormId")
	}
	pixelGated := meta.IsWebsiteLeads(asDispatched.Objective, asDispatched.ConversionEvent, asDispatched.CustomConversionID) ||
		(meta.IsConversions(asDispatched.Objective) && os.Getenv(constants.EnvMetaConversionsPixelRoleEnabled) == "true")
	if pixelGated && metaIDSet(cfg.PixelID, asDispatched.PixelID) {
		set = append(set, "pixelId")
	}
	if metaIDSet(cfg.CustomConversionID, asDispatched.CustomConversionID) {
		set = append(set, "customConversionId")
	}
	if metaIDSet(cfg.BoostInstagram, asDispatched.BoostInstagram) {
		set = append(set, "boostInstagramMedia")
	}
	if metaIDSet(cfg.PartnerPage, asDispatched.PartnerPage) {
		set = append(set, "partnerPageId")
	}
	if metaIDSet(cfg.PartnerInstagram, asDispatched.PartnerInstagram) {
		set = append(set, "partnerInstagramUserId")
	}
	if cfg.Targeting != nil {
		if len(cfg.Targeting.CustomAudiences) > 0 {
			set = append(set, "targeting.customAudiences")
		}
		if len(cfg.Targeting.ExcludedCustomAudiences) > 0 {
			set = append(set, "targeting.excludedCustomAudiences")
		}
	}
	for i, s := range adSets {
		if s.Targeting == nil {
			continue
		}
		if len(s.Targeting.CustomAudiences) > 0 {
			set = append(set, "adSets entry "+strconv.Itoa(i+1)+" targeting.customAudiences")
		}
		if len(s.Targeting.ExcludedCustomAudiences) > 0 {
			set = append(set, "adSets entry "+strconv.Itoa(i+1)+" targeting.excludedCustomAudiences")
		}
	}
	if cfg.BrandSafety != nil && len(cfg.BrandSafety.ExcludedPublisherListIDs) > 0 {
		set = append(set, "brandSafety.excludedPublisherListIds")
	}
	return set
}

// metaIDSet reports whether an id field holds any value but null or "", as written or as the
// dispatcher decodes it.
func metaIDSet(raw json.RawMessage, dispatched string) bool {
	v := strings.TrimSpace(string(raw))
	return (v != "" && v != "null" && v != `""`) || strings.TrimSpace(dispatched) != ""
}

// metaMarketingOpsForbiddenMessage is the 403 sentence for the gated metaConfig fields, worded as
// marketingOpsForbiddenMessage is for Google. Service-authored: it names service-derived inputs only.
func metaMarketingOpsForbiddenMessage(fields []string) string {
	return "metaConfig inputs that name a resource on the shared Meta ad account, or a partner, require " +
		"the global_marketing_ops role on this project: " + strings.Join(fields, ", ")
}

// LinkedInMarketingOpsInputs names the linkedInConfig inputs this config sets that name a
// resource on the connected LinkedIn ad account, so that only global_marketing_ops may send them
// (#552): audienceMatchingSegments and dynamicSegments (matched and retargeting audiences) in any
// targeting.include clause ("linkedInConfig.targeting.include[1].dynamicSegments") or in
// targeting.exclude, conversions, the conversion rules associated with the campaign, and
// leadGenForm (#664), the Lead Gen Form its creatives open, and campaignGroupId (#1066), the
// existing campaign group the campaign is created in. Ad
// segments and conversion rules belong to the ad account, and the LF system account is the
// fallback connection of every project without its own, so one foundation's executive director
// could otherwise target, exclude or attach resources built for another — the same decision as
// googleAdsConfig.conversionActions (#505). The other targeting facets name LinkedIn's own
// taxonomies (skills, titles, industries…), not account resources, and are not gated.
//
// Any non-empty list counts, whatever its entries hold, so this agrees with the dispatcher
// whatever its own validation later says. Clause positions are 0-based like the dispatcher's
// refusals, and every name is service-derived. A config that fails to decode reports what the
// decoder populated, as GoogleAdsMarketingOpsInputs does.
func LinkedInMarketingOpsInputs(config json.RawMessage) []string {
	if len(config) == 0 {
		return nil
	}
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(config, &envelope); err != nil {
		return nil
	}
	raw, ok := envelope["linkedInConfig"]
	if !ok || len(raw) == 0 {
		return nil
	}
	var cfg struct {
		Targeting *struct {
			Include []map[string][]string `json:"include"`
			Exclude map[string][]string   `json:"exclude"`
		} `json:"targeting"`
		Conversions []string `json:"conversions"`
		AdAccountID string   `json:"adAccountId"`
		LeadGenForm string   `json:"leadGenForm"`
	}
	_ = json.Unmarshal(raw, &cfg) // see above: a partial decode is still inspected
	var set []string
	// adAccountId (#581): while account selection is on it can name one of the LF system row's
	// granted accounts, i.e. spend another foundation's money under that foundation's page, so
	// any non-empty value is ops-only (the 2026-11-05 owner decision: shared-account selectors
	// stay global_marketing_ops). The service does not resolve the connection, so it cannot tell
	// the default account from a grant; the default needs no adAccountId at all, which is how an
	// executive director creates. While the flag is off only the connection's own account is
	// accepted, so nothing is gated.
	if strings.TrimSpace(cfg.AdAccountID) != "" && os.Getenv(constants.EnvLinkedInAdsAccountSelectionEnabled) == "true" {
		set = append(set, "linkedInConfig.adAccountId")
	}
	if len(cfg.Conversions) > 0 {
		set = append(set, "linkedInConfig.conversions")
	}
	// leadGenForm (#664) names a Lead Gen Form of the ad account, like conversions a resource
	// another foundation may have built in the shared LF account, so it is ops-only too.
	if strings.TrimSpace(cfg.LeadGenForm) != "" {
		set = append(set, "linkedInConfig.leadGenForm")
	}
	// campaignGroupId (#1066) names a campaign group of the ad account, which on the shared LF
	// account may be another foundation's; a create in it can also widen its end, lengthening that
	// group's other open-ended campaigns. Ops-only, like leadGenForm. null and "" are absent.
	if anyKeyOccurrenceSet(raw, linkedin.FieldCampaignGroupID) {
		set = append(set, "linkedInConfig.campaignGroupId")
	}
	if cfg.Targeting == nil {
		return set
	}
	segmentKeys := []string{linkedin.FacetAudienceMatchingSegments, linkedin.FacetDynamicSegments}
	for i, clause := range cfg.Targeting.Include {
		for _, k := range segmentKeys {
			if len(clause[k]) > 0 {
				set = append(set, "linkedInConfig.targeting.include["+strconv.Itoa(i)+"]."+k)
			}
		}
	}
	for _, k := range segmentKeys {
		if len(cfg.Targeting.Exclude[k]) > 0 {
			set = append(set, "linkedInConfig.targeting.exclude."+k)
		}
	}
	return set
}

// anyKeyOccurrenceSet reports whether ANY member of the JSON object obj whose key matches key,
// ignoring case, holds a value other than null or "". Every occurrence is read, not the one a
// decoder keeps: encoding/json matches keys case-insensitively and a later null leaves a string
// field unchanged, so {"campaignGroupId":"555","campaigngroupid":null} reaches the dispatcher as
// "555" while a single-value read sees null (#1066 review). A mistyped value (a number, an object)
// counts as set. A member after a syntax error is not read; such a config fails the dispatcher's
// strict decode anyway.
func anyKeyOccurrenceSet(obj json.RawMessage, key string) bool {
	dec := json.NewDecoder(bytes.NewReader(obj))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return false
	}
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return false
		}
		k, _ := t.(string)
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return false
		}
		if s := strings.TrimSpace(string(v)); strings.EqualFold(k, key) && s != "null" && s != `""` {
			return true
		}
	}
	return false
}

// linkedInMarketingOpsForbiddenMessage is the 403 sentence for the gated LinkedIn inputs.
// Service-authored, like marketingOpsForbiddenMessage.
func linkedInMarketingOpsForbiddenMessage(fields []string) string {
	return "linkedInConfig inputs that name a resource on the LinkedIn ad account require " +
		"the global_marketing_ops role on this project: " + strings.Join(fields, ", ")
}

// requireMarketingOpsForSharedAccountInputs refuses a google-ads, meta-ads, reddit-ads, linkedin-ads,
// twitter-ads or microsoft-ads create that sets any GoogleAdsMarketingOpsInputs,
// MetaMarketingOpsInputs, RedditMarketingOpsInputs (#549), LinkedInMarketingOpsInputs,
// TwitterMarketingOpsInputs or MicrosoftMarketingOpsInputs field
// (each counted only when its platform is selected, since only that platform's dispatcher
// reads it) unless the caller holds global_marketing_ops on the path project. One check per
// request, however many fields and platforms are set; the 403 names every gated field, each
// platform's in its own sentence.
//
// The gateway admits every campaign_manager to create-campaigns, and campaign_manager is
// `executive_director or global_marketing_ops` (lfx-v2-helm model.fga): it includes each
// foundation's executive directors. Audiences, user lists, custom segments, shared sets and conversion
// actions are resources of the Google Ads account every foundation shares — and custom audiences
// of the Meta ad account every foundation shares — so a campaign_manager check alone
// would let one foundation's ED target or reuse resources built for another. The gateway cannot
// narrow this itself because the inputs are in the body, not the route, so the check is made
// here, on the same relation the marketing-ops-api gateway rule uses for the conversion-actions
// read (#486).
//
// Fail closed: no checker, no actor, or a check that could not be completed answers 503, and
// only a definite grant admits the request.
//
// The linkedin-ads inputs (LinkedInMarketingOpsInputs, #552), the twitter-ads inputs
// (TwitterMarketingOpsInputs, #564) and the microsoft-ads inputs (MicrosoftMarketingOpsInputs,
// #563) take the same one check when their platform is selected.
func (s *BriefService) requireMarketingOpsForSharedAccountInputs(ctx context.Context, projectSlug string, platforms []model.Provider, config json.RawMessage) error {
	var googleFields, metaFields, redditFields, linkedInFields, twitterFields, microsoftFields []string
	if slices.Contains(platforms, model.ProviderGoogleAds) {
		googleFields = GoogleAdsMarketingOpsInputs(config)
	}
	if slices.Contains(platforms, model.ProviderMetaAds) {
		metaFields = MetaMarketingOpsInputs(config)
	}
	if slices.Contains(platforms, model.ProviderRedditAds) {
		redditFields = RedditMarketingOpsInputs(config)
	}
	if slices.Contains(platforms, model.ProviderLinkedInAds) {
		linkedInFields = LinkedInMarketingOpsInputs(config)
	}
	if slices.Contains(platforms, model.ProviderTwitterAds) {
		twitterFields = TwitterMarketingOpsInputs(config)
	}
	if slices.Contains(platforms, model.ProviderMicrosoftAds) {
		microsoftFields = MicrosoftMarketingOpsInputs(config)
	}
	if len(googleFields) == 0 && len(metaFields) == 0 && len(redditFields) == 0 && len(linkedInFields) == 0 && len(twitterFields) == 0 && len(microsoftFields) == 0 {
		return nil
	}
	var configKeys, sentences []string
	var all []string
	if len(googleFields) > 0 {
		configKeys = append(configKeys, "googleAdsConfig")
		sentences = append(sentences, marketingOpsForbiddenMessage(googleFields))
		all = append(all, googleFields...)
	}
	if len(metaFields) > 0 {
		configKeys = append(configKeys, "metaConfig")
		sentences = append(sentences, metaMarketingOpsForbiddenMessage(metaFields))
		all = append(all, metaFields...)
	}
	if len(redditFields) > 0 {
		configKeys = append(configKeys, "redditConfig")
		sentences = append(sentences, redditMarketingOpsForbiddenMessage(redditFields))
		all = append(all, redditFields...)
	}
	if len(linkedInFields) > 0 {
		configKeys = append(configKeys, "linkedInConfig")
		sentences = append(sentences, linkedInMarketingOpsForbiddenMessage(linkedInFields))
		all = append(all, linkedInFields...)
	}
	if len(twitterFields) > 0 {
		configKeys = append(configKeys, "twitterConfig")
		sentences = append(sentences, twitterMarketingOpsForbiddenMessage(twitterFields))
		all = append(all, twitterFields...)
	}
	if len(microsoftFields) > 0 {
		configKeys = append(configKeys, "microsoftConfig")
		sentences = append(sentences, microsoftMarketingOpsForbiddenMessage(microsoftFields))
		all = append(all, microsoftFields...)
	}
	named := strings.Join(all, ", ")
	unavailable := &briefs.ConnServiceUnavailableError{Code: "503",
		Message: "could not verify the global_marketing_ops role that these " + strings.Join(configKeys, " and ") +
			" inputs require (" + named + "); retry, or omit them"}
	return s.requireGlobalMarketingOps(ctx, projectSlug, named, unavailable, &briefs.ForbiddenError{Code: "403", Message: strings.Join(sentences, "; ")})
}

// requireGlobalMarketingOps is the one fail-closed global_marketing_ops check behind every
// service-side ops gate: nil only on a definite grant; unavailable when there is no checker, no
// authenticated username, or the check failed; forbidden on a definite denial. named is what the
// log lines say is being gated.
func (s *BriefService) requireGlobalMarketingOps(ctx context.Context, projectSlug, named string, unavailable, forbidden error) error {
	checker := s.marketingOpsChecker()
	if checker == nil {
		slog.ErrorContext(ctx, "refusing shared-account inputs: no marketing-ops checker is configured (NATS_URL empty?)",
			"project_id", projectSlug, "fields", named)
		return unavailable
	}
	actor := actorFromCtx(ctx)
	if actor == nil || actor.Username == "" {
		slog.ErrorContext(ctx, "refusing shared-account inputs: the request carries no authenticated username",
			"project_id", projectSlug, "fields", named)
		return unavailable
	}
	ok, err := checker.IsGlobalMarketingOps(ctx, projectSlug, actor.Username)
	if err != nil {
		slog.ErrorContext(ctx, "refusing shared-account inputs: the global_marketing_ops check failed",
			"project_id", projectSlug, "fields", named, "error", err)
		return unavailable
	}
	if !ok {
		slog.WarnContext(ctx, "refused shared-account inputs from a caller without global_marketing_ops",
			"project_id", projectSlug, "fields", named)
		return forbidden
	}
	return nil
}
