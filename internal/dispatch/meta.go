// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// metaCreds is the credential shape stored (encrypted) for a Meta connection. Meta
// authenticates with a single long-lived OAuth2 access token.
// metaCreds mirrors MetaAdsCredentials's field name (no json tag) — the persisted
// JSON key is the Go field name (AccessToken), see redditCreds.
type metaCreds struct {
	AccessToken string
}

// metaConfig is the per-platform campaign config the caller passes for Meta in
// CreateCampaigns' Input.Config (delivered here as the Dispatch `config`).
//
// Budget is in whole units of the ad ACCOUNT's currency (NOT USD — the client does
// no FX conversion). CurrencyOffset optionally overrides the account's minor-unit
// scale; when zero the client derives it from the account's ISO currency during its
// preflight.
type metaConfig struct {
	Budget         float64        `json:"budget"`
	LifetimeBudget bool           `json:"lifetimeBudget"`
	StartDate      string         `json:"startDate"` // YYYY-MM-DD
	EndDate        string         `json:"endDate"`   // YYYY-MM-DD
	Objective      string         `json:"objective"` // awareness|traffic|engagement|leads|conversions
	GeoTargets     []string       `json:"geoTargets"`
	Placements     meta.Placement `json:"placements"`
	PixelID        string         `json:"pixelId"`
	// InstagramUserID (IGSID) binds the ad creative to an Instagram account. Meta needs it to
	// PUBLISH an Instagram placement (the default placements include Instagram Feed), but an
	// absent value is not refused here; a non-numeric one is (checkMetaPublishIdentity). The
	// client sends it only when an Instagram placement is enabled (meta.UsesInstagram).
	InstagramUserID string `json:"instagramUserId"`
	// PartnerPageID and PartnerInstagramUserID name a partner on every creative, beside the connection's
	// Page (#1224). Refused while META_PARTNERSHIP_ADS_ENABLED is not "true" (checkMetaPartner), and gated on
	// global_marketing_ops (service.MetaMarketingOpsInputs): Meta may ask the partner for permission.
	PartnerPageID          string `json:"partnerPageId,omitempty"`
	PartnerInstagramUserID string `json:"partnerInstagramUserId,omitempty"`
	// DSABeneficiary and DSAPayor are the EU DSA advertiser/payer disclosures, set on the ad
	// set. Both are REQUIRED, and refused with a 400 when missing, whenever geoTargets include
	// an EU territory (meta.DSATargets); a one-sided pair is always refused.
	DSABeneficiary string           `json:"dsaBeneficiary"`
	DSAPayor       string           `json:"dsaPayor"`
	Variants       []meta.AdVariant `json:"variants"`
	// CurrencyOffset is a FALLBACK minor-unit scale (1 for zero-decimal currencies like
	// JPY, 100 for most), NOT an unconditional override: the client's preflight derives
	// the offset from the account's currency and that is authoritative — a supplied value
	// is used only when the currency can't be resolved, and a value conflicting with a
	// recognized account currency is REJECTED by the client during dispatch. Because
	// CreateCampaigns is asynchronous (a 202 is returned before dispatch runs), that
	// rejection fails the platform job BEFORE any mutating Meta call — it is a pre-create
	// dispatch failure, not a synchronous 4xx on the campaign request. Left 0 → derived.
	CurrencyOffset int64 `json:"currencyOffset"`
	// Bidding is the optional per-campaign bidding choice (bidding.go). Omitted means automatic
	// (LOWEST_COST_WITHOUT_CAP, COST_CAP with CostCap or LOWEST_COST_WITH_MIN_ROAS with MinROAS); manual creates a link-click bid cap — see metaBidPlan.
	Bidding *biddingConfig `json:"bidding,omitempty"`
	// CallToAction is the button on every ad (#550), meta.NormalizeCallToAction's allow-list;
	// empty keeps LEARN_MORE. Refused while META_CALL_TO_ACTION_ENABLED is not "true".
	CallToAction string `json:"callToAction"`
	// ConversionEvent is the conversions objective's custom_event_type (#550),
	// meta.NormalizeConversionEvent's allow-list; empty keeps PURCHASE. Refused while
	// META_CONVERSION_EVENT_ENABLED is not "true". On the leads objective it makes a website leads
	// campaign instead (#1134, meta.IsWebsiteLeads): it needs PixelID, refuses LeadFormID and manual
	// bidding, and is refused while META_WEBSITE_LEADS_ENABLED is not "true"; empty keeps leads'
	// other mappings. Refused on any other objective.
	ConversionEvent string `json:"conversionEvent"`
	// CustomConversionID is the custom conversion a conversions or leads ad set optimizes for (#1139),
	// in place of PixelID and ConversionEvent; meta.NormalizeCustomConversion's rules. On leads it makes
	// a website leads campaign. Refused while META_CUSTOM_CONVERSION_ENABLED is not "true", the only flag
	// it needs. It names a resource of the shared ad account, so only global_marketing_ops may send it
	// (service.MetaMarketingOpsInputs). omitempty keeps the snapshot of a config without it as it was.
	CustomConversionID string `json:"customConversionId,omitempty"`
	// Format is the creative format (#550 gap 10): "" or "single" keeps one ad per variant;
	// "carousel" builds one ad whose 2-10 cards are the variants. Refused while
	// META_CAROUSEL_ENABLED is not "true" (checkMetaFormat). "boost" (#1136) builds one ad from
	// BoostPost or BoostInstagramMedia.
	Format string `json:"format"`
	// BoostPost is the existing post of the connection's Page a "boost" promotes (#1136), as
	// <page id>_<post id>. Refused without that format, and while META_BOOST_POST_ENABLED is not
	// "true" (checkMetaBoost).
	BoostPost string `json:"boostPost,omitempty"`
	// BoostInstagramMedia is the existing Instagram post a "boost" promotes instead (#1202), a numeric
	// id published by InstagramUserID. Refused without that format or beside BoostPost, and while
	// META_BOOST_INSTAGRAM_ENABLED is not "true" (checkMetaBoost).
	BoostInstagramMedia string `json:"boostInstagramMedia,omitempty"`
	// DynamicCreative makes one ad from several images and texts (#1154), in place of Variants;
	// meta.NormalizeDynamicCreative's rules. Refused while META_DYNAMIC_CREATIVE_ENABLED is not "true"
	// (checkMetaDynamicCreative). Null or absent changes nothing.
	DynamicCreative *meta.DynamicCreative `json:"dynamicCreative,omitempty"`
	// Targeting is the optional audience targeting (#550): age, gender, custom audiences to include
	// and exclude, and the Advantage+ audience flag. Refused while META_AUDIENCE_TARGETING_ENABLED is
	// not "true" (metaTargetingEnabled); the later fields (locales, devicePlatforms, interests, regions,
	// cities, behaviors, workPositions, userOs, zips, excludedRegions, excludedCities, cityRadius, narrow, geoMarkets, customLocations) have their own flags
	// (checkMetaTargeting). Validated by meta.NormalizeAudienceTargeting. Null or absent targets as
	// before.
	Targeting *meta.AudienceTargeting `json:"targeting,omitempty"`
	// OptimizationGoal is the ad set's optimization goal, one meta.NormalizeOptimizationGoal accepts for
	// the objective; empty keeps the objective's own goal. LINK_CLICKS and LANDING_PAGE_VIEWS (#550, gap
	// 11) need META_OPTIMIZATION_GOAL_ENABLED "true", VALUE (#1187) META_VALUE_BIDDING_ENABLED, every other
	// goal (#1159) META_MORE_OPTIMIZATION_GOALS_ENABLED. Refused with manual bidding unless LINK_CLICKS (metaBidPlan),
	// and beside what checkMetaGoalOptions refuses.
	OptimizationGoal string `json:"optimizationGoal"`
	// FrequencyCap is the awareness ad set's impressions-per-person cap (#550, gap 18),
	// meta.NormalizeFrequencyCap's rules. Refused on any other objective and while
	// META_FREQUENCY_CAP_ENABLED is not "true". Null or absent sends nothing.
	FrequencyCap *meta.FrequencyCap `json:"frequencyCap,omitempty"`
	// AttributionSetting is the conversions ad set's attribution window (#964), sent as its
	// attribution_spec; meta.NormalizeAttributionSetting's rules. Refused on any other objective and
	// while META_ATTRIBUTION_SETTING_ENABLED is not "true". Null or absent keeps Meta's default.
	AttributionSetting *meta.AttributionSetting `json:"attributionSetting,omitempty"`
	// LeadFormID is an existing Instant Form of the connection's Page (#550, gap 8). With the leads
	// objective it makes the campaign a real lead ad (OUTCOME_LEADS, the form on every creative);
	// empty keeps leads' interim traffic mapping, unless ConversionEvent or CustomConversionID is set. Refused on any other
	// objective, with manual bidding (metaBidPlan), with a button a form cannot carry, and while META_LEAD_FORMS_ENABLED is
	// not "true". meta.NormalizeLeadForm checks the id shape; the client reads the form before the
	// first write.
	LeadFormID string `json:"leadFormId"`
	// CallPhoneNumber is the number the ads' button calls (#1226), on the leads objective only. Refused by
	// meta.NormalizeCallAd's and meta.CheckCallTargets' rules, and while META_CALL_ADS_ENABLED is not
	// "true" (checkMetaCallAd). omitempty keeps the snapshot of a config without it as it was.
	CallPhoneNumber string `json:"callPhoneNumber,omitempty"`
	// MessageApp is the app the ads' button opens a chat in (#1228), messenger or instagram, on the
	// engagement objective only. Refused by meta.NormalizeMessageAd's and meta.CheckMessageCreatives' rules,
	// and while META_MESSAGE_ADS_ENABLED is not "true" (checkMetaMessageCreate). omitempty keeps the snapshot
	// of a config without it as it was.
	MessageApp string `json:"messageApp,omitempty"`
	// AdSchedule runs the ad set only on some days and hours in the ad account's time zone (#550,
	// gap 16), meta.NormalizeAdSchedule's rules: a lifetime budget only. Refused while
	// META_AD_SCHEDULE_ENABLED is not "true". Null or absent sends nothing.
	AdSchedule *meta.AdSchedule `json:"adSchedule,omitempty"`
	// SpendCap is the campaign's spend_cap (#835), in whole units of the ad ACCOUNT's currency like
	// Budget: Meta stops the campaign once it has spent this much. Null or absent sends nothing.
	// Refused when not positive, and while META_SPEND_CAP_ENABLED is not "true" (checkMetaSpendCap);
	// the client refuses one under 100 USD on a USD account before its first write.
	SpendCap *float64 `json:"spendCap,omitempty"`
	// SpecialAdCategories declares a housing, employment or financial campaign (#1029),
	// meta.NormalizeSpecialAdCategories' rules, and SpecialAdCategoryCountries the countries it is
	// declared for (empty declares the targeted ones). A category restricts Targeting. Refused while
	// META_SPECIAL_AD_CATEGORIES_ENABLED is not "true" (checkMetaSpecialAdCategories). Null, empty
	// or absent sends no category.
	SpecialAdCategories []string `json:"specialAdCategories,omitempty"`
	// SpecialAdCategoryCountries are the countries the category is declared for; empty means the
	// targeted ones.
	SpecialAdCategoryCountries []string `json:"specialAdCategoryCountries,omitempty"`
	// CostCap is the average cost per result to aim for (#1038), in whole units of the ad ACCOUNT's
	// currency like Budget: the ad set is created with bid_strategy COST_CAP. Null or absent keeps
	// the bidding object's choice. Refused by meta.CheckCostCap's rules, and while
	// META_COST_CAP_ENABLED is not "true" (checkMetaCostCap).
	CostCap *float64 `json:"costCap,omitempty"`
	// MinROAS is the lowest return on ad spend to accept (#1187), a ratio: the ad set is created with
	// bid_strategy LOWEST_COST_WITH_MIN_ROAS. Null or absent sends none. Refused by meta.CheckMinROAS's
	// rules, which need optimizationGoal VALUE, and while META_VALUE_BIDDING_ENABLED is not "true".
	MinROAS *float64 `json:"minRoas,omitempty"`
	// BrandSafety is the ad set's brand-safety content filter levels and excluded Publisher Block
	// Lists (#835), sent in its targeting spec; meta.NormalizeBrandSafety's rules. Refused while
	// META_BRAND_SAFETY_ENABLED is not "true" (checkMetaBrandSafety). The block list ids name
	// resources of the shared ad account, so only global_marketing_ops may send them
	// (service.MetaMarketingOpsInputs). Null or absent sends nothing.
	BrandSafety *meta.BrandSafety `json:"brandSafety,omitempty"`
	// AdvantageCreative opts every creative's Advantage+ creative features in (#831): true sends
	// each one OPT_IN, false or absent OPT_OUT. Multi-advertiser ads are OPT_OUT either way. Sent
	// only while META_ADVANTAGE_CREATIVE_ENABLED is "true" (metaCreativeEnrollment); off, true is
	// refused and nothing is sent.
	AdvantageCreative bool `json:"advantageCreative"`
	// AdvantagePlacements is Advantage+ placements (#1037): the ad set is sent without placement
	// fields and Meta chooses among all of them. Refused with placements, and while
	// META_ADVANTAGE_PLACEMENTS_ENABLED is not "true" (checkMetaAdvantagePlacements). omitempty keeps
	// the snapshot of a config without it as it was.
	AdvantagePlacements bool `json:"advantagePlacements,omitempty"`
	// AdSets makes several ad sets that run the same ads (#1161), each with its own name, budget,
	// geoTargets and targeting, in place of the campaign-level three. Refused while META_AD_SETS_ENABLED
	// is not "true" (decodeMetaAdSets, whose strict decode replaces this one). Its custom audiences need
	// global_marketing_ops (service.MetaMarketingOpsInputs).
	AdSets []meta.AdSetInput `json:"adSets,omitempty"`
	// CampaignBudget makes Budget the campaign's, shared out by Meta across its ad sets (#1205), in place
	// of a budget per ad set; AdSets entries then carry none. meta.CheckCampaignBudget's rules. Refused
	// while META_CAMPAIGN_BUDGET_ENABLED is not "true" (checkMetaCampaignBudget).
	CampaignBudget bool `json:"campaignBudget,omitempty"`
	// AdvantagePlus asks for an Advantage+ sales or leads campaign (#1233). meta.CheckAdvantagePlus's rules.
	// Refused while META_ADVANTAGE_PLUS_ENABLED is not "true" (checkMetaAdvantagePlus).
	AdvantagePlus bool `json:"advantagePlus,omitempty"`
}

// metaCreativeOptionDisabled refuses a creative option this deployment has not opted in to. It
// wraps domain.ErrCreateConfigInvalid (a 400 before any job exists) and is a PreflightRefusal (the
// job reports it verbatim).
func metaCreativeOptionDisabled(field, env string) error {
	return domain.WrapPreflightRefusal(fmt.Errorf("%w: metaConfig.%s is disabled on this deployment (%s is not \"true\"); omit %s, or ask an operator to set %s to \"true\"",
		domain.ErrCreateConfigInvalid, field, env, field, env))
}

// checkMetaCreativeOptions refuses a callToAction, customConversionId, conversionEvent, optimizationGoal or
// leadFormId the create cannot send (#550, #1139):
// either one while its deployment flag is off — read per call, and only the exact value "true"
// enables it — and otherwise a value the client's allow-lists refuse. A blank value is absent.
func checkMetaCreativeOptions(cfg metaConfig) error {
	if strings.TrimSpace(cfg.CallToAction) != "" {
		if os.Getenv(constants.EnvMetaCallToActionEnabled) != "true" {
			return metaCreativeOptionDisabled("callToAction", constants.EnvMetaCallToActionEnabled)
		}
		if _, err := meta.NormalizeCallToAction(cfg.CallToAction); err != nil {
			return err
		}
	}
	// Manual bidding beside a custom conversion is metaBidPlan's refusal.
	if strings.TrimSpace(cfg.CustomConversionID) != "" {
		if os.Getenv(constants.EnvMetaCustomConversionEnabled) != "true" {
			return metaCreativeOptionDisabled("customConversionId", constants.EnvMetaCustomConversionEnabled)
		}
		if _, err := meta.NormalizeCustomConversion(meta.CampaignInput{
			Objective: cfg.Objective, CustomConversionID: cfg.CustomConversionID,
			PixelID: cfg.PixelID, ConversionEvent: cfg.ConversionEvent, LeadFormID: cfg.LeadFormID,
		}); err != nil {
			return err
		}
	}
	if strings.TrimSpace(cfg.ConversionEvent) != "" {
		// On the leads objective the event has its own flag (#1134), and only that one.
		env := constants.EnvMetaConversionEventEnabled
		if meta.IsWebsiteLeads(cfg.Objective, cfg.ConversionEvent, cfg.CustomConversionID) {
			env = constants.EnvMetaWebsiteLeadsEnabled
		}
		if os.Getenv(env) != "true" {
			return metaCreativeOptionDisabled("conversionEvent", env)
		}
		if _, err := meta.NormalizeConversionEvent(cfg.Objective, cfg.ConversionEvent); err != nil {
			return err
		}
		if err := meta.CheckWebsiteLeads(cfg.Objective, cfg.ConversionEvent, cfg.PixelID, cfg.LeadFormID); err != nil {
			return err
		}
	}
	if strings.TrimSpace(cfg.OptimizationGoal) != "" {
		// The goals of #1159 have their own flag, as VALUE does (#1187), and only that one.
		env := constants.EnvMetaMoreOptimizationGoalsEnabled
		switch {
		case strings.TrimSpace(cfg.MessageApp) != "":
			env = constants.EnvMetaMessageAdsEnabled // a message ad's goals come with it (#1228)
		case meta.IsTrafficClickGoal(cfg.OptimizationGoal):
			env = constants.EnvMetaOptimizationGoalEnabled
		case meta.IsValueGoal(cfg.OptimizationGoal):
			env = constants.EnvMetaValueBiddingEnabled
		}
		if os.Getenv(env) != "true" {
			return metaCreativeOptionDisabled("optimizationGoal", env)
		}
		if _, err := meta.NormalizeOptimizationGoal(cfg.Objective, cfg.LeadFormID, cfg.MessageApp, cfg.OptimizationGoal); err != nil {
			return err
		}
		if err := meta.CheckValueGoal(cfg.OptimizationGoal, cfg.ConversionEvent, cfg.CustomConversionID); err != nil {
			return err
		}
	}
	if strings.TrimSpace(cfg.LeadFormID) != "" {
		if os.Getenv(constants.EnvMetaLeadFormsEnabled) != "true" {
			return metaCreativeOptionDisabled("leadFormId", constants.EnvMetaLeadFormsEnabled)
		}
		if _, err := meta.NormalizeLeadForm(cfg.Objective, cfg.LeadFormID); err != nil {
			return err
		}
		if err := meta.CheckLeadFormCallToAction(cfg.CallToAction); err != nil {
			return err
		}
	}
	return nil
}

// metaAdvantageCreativeEnabled reports whether this deployment sends the Advantage+ creative and
// multi-advertiser settings on every creative (#831). Read per call, so it flips without a rebuild;
// only the exact value "true" enables it.
func metaAdvantageCreativeEnabled() bool {
	return os.Getenv(constants.EnvMetaAdvantageCreativeEnabled) == "true"
}

// checkMetaAdvantageCreative refuses metaConfig.advantageCreative true while
// META_ADVANTAGE_CREATIVE_ENABLED is not "true": the opt-in would otherwise be dropped silently.
// false is the default the flag sends, so it is accepted either way.
func checkMetaAdvantageCreative(cfg metaConfig) error {
	if cfg.AdvantageCreative && !metaAdvantageCreativeEnabled() {
		return metaCreativeOptionDisabled("advantageCreative", constants.EnvMetaAdvantageCreativeEnabled)
	}
	return nil
}

// checkMetaAdvantagePlacements refuses metaConfig.advantagePlacements true while
// META_ADVANTAGE_PLACEMENTS_ENABLED is not exactly "true" (read per call), and otherwise beside a
// chosen placement (meta.CheckAutomaticPlacements).
func checkMetaAdvantagePlacements(cfg metaConfig) error {
	if cfg.AdvantagePlacements && os.Getenv(constants.EnvMetaAdvantagePlacementsEnabled) != "true" {
		return metaCreativeOptionDisabled("advantagePlacements", constants.EnvMetaAdvantagePlacementsEnabled)
	}
	return meta.CheckAutomaticPlacements(metaPlacements(cfg))
}

// checkMetaPlacements refuses a metaConfig.placements that names a placement of #1145, on or off, while
// META_MORE_PLACEMENTS_ENABLED is not exactly "true" (read per call), and otherwise placements Meta does
// not accept together (meta.CheckPlacements) or on the objective (meta.CheckPlacementObjective).
func checkMetaPlacements(cfg metaConfig) error {
	if field := cfg.Placements.Named(); field != "" && os.Getenv(constants.EnvMetaMorePlacementsEnabled) != "true" {
		return metaCreativeOptionDisabled("placements."+field, constants.EnvMetaMorePlacementsEnabled)
	}
	if err := meta.CheckPlacements(metaPlacements(cfg)); err != nil {
		return err
	}
	return meta.CheckPlacementObjective(cfg.Placements, cfg.Objective, cfg.LeadFormID)
}

// checkMetaCreatePlacements is checkMetaPlacements plus the rule that depends on the ads, which the
// audience estimate does not read.
func checkMetaCreatePlacements(cfg metaConfig) error {
	if err := checkMetaPlacements(cfg); err != nil {
		return err
	}
	return meta.CheckPlacementVideo(metaPlacements(cfg), cfg.Format, cfg.Variants)
}

// metaPlacements is meta.CampaignInput.Placements for cfg.
func metaPlacements(cfg metaConfig) meta.Placement {
	p := cfg.Placements
	p.Automatic = cfg.AdvantagePlacements
	return p
}

// metaCreativeEnrollment is meta.CampaignInput.CreativeEnrollment for cfg: "" while the flag is
// off (creatives unchanged), else OPT_IN when the caller opted in and OPT_OUT otherwise.
func metaCreativeEnrollment(cfg metaConfig) string {
	switch {
	case !metaAdvantageCreativeEnabled():
		return ""
	case cfg.AdvantageCreative:
		return meta.EnrollOptIn
	default:
		return meta.EnrollOptOut
	}
}

// checkMetaGoalOptions refuses what metaConfig.optimizationGoal cannot be combined with (#1159): a
// frequency cap, a cost cap or the ads. The goal itself is checkMetaCreativeOptions'. The caps are passed
// apart from cfg because PreflightCreate decodes each on its own.
func checkMetaGoalOptions(cfg metaConfig, frequencyCap *meta.FrequencyCap, costCap *float64) error {
	if err := meta.CheckGoalDelivery(cfg.OptimizationGoal, frequencyCap != nil, costCap != nil); err != nil {
		return err
	}
	return meta.CheckGoalCreatives(cfg.OptimizationGoal, cfg.Format, cfg.Variants)
}

// checkMetaFrequencyCap refuses a metaConfig.frequencyCap while META_FREQUENCY_CAP_ENABLED is not
// exactly "true", and otherwise one meta.NormalizeFrequencyCap refuses. Nil is no cap. It is not
// part of checkMetaCreativeOptions: PreflightCreate's best-effort decode can leave a partly filled
// cap behind a type error, so PreflightCreate passes the cap decodeMetaFrequencyCap read instead.
func checkMetaFrequencyCap(objective string, f *meta.FrequencyCap) error {
	if f == nil {
		return nil
	}
	if os.Getenv(constants.EnvMetaFrequencyCapEnabled) != "true" {
		return metaCreativeOptionDisabled("frequencyCap", constants.EnvMetaFrequencyCapEnabled)
	}
	return meta.NormalizeFrequencyCap(objective, f)
}

// checkMetaAttributionSetting refuses a metaConfig.attributionSetting while
// META_ATTRIBUTION_SETTING_ENABLED is not exactly "true", and otherwise one
// meta.NormalizeAttributionSetting refuses. Nil is Meta's default. Like checkMetaFrequencyCap,
// PreflightCreate passes the setting decodeMetaAttributionSetting read.
func checkMetaAttributionSetting(objective string, a *meta.AttributionSetting) error {
	if a == nil {
		return nil
	}
	if os.Getenv(constants.EnvMetaAttributionSettingEnabled) != "true" {
		return metaCreativeOptionDisabled("attributionSetting", constants.EnvMetaAttributionSettingEnabled)
	}
	return meta.NormalizeAttributionSetting(objective, a)
}

// checkMetaAdSchedule refuses a metaConfig.adSchedule while META_AD_SCHEDULE_ENABLED is not exactly
// "true", and otherwise one meta.NormalizeAdSchedule refuses (a daily budget included). Nil is no
// schedule. Like checkMetaFrequencyCap, PreflightCreate passes the schedule decodeMetaAdSchedule read.
func checkMetaAdSchedule(lifetimeBudget bool, s *meta.AdSchedule) error {
	if s == nil {
		return nil
	}
	if os.Getenv(constants.EnvMetaAdScheduleEnabled) != "true" {
		return metaCreativeOptionDisabled("adSchedule", constants.EnvMetaAdScheduleEnabled)
	}
	_, err := meta.NormalizeAdSchedule(lifetimeBudget, s)
	return err
}

// checkMetaVideoVariants refuses a variant's videoAssetId the create cannot send (#550 gap 9): any
// while META_VIDEO_ENABLED is not exactly "true" (read per call), one that is not a uuid, one
// alongside an imageUrl, one alongside an imageAssetId (the video's thumbnail, #1031) that is not a
// uuid or is sent while META_VIDEO_THUMBNAIL_ENABLED is not exactly "true", and one on a
// lead form create (leadFormId) while META_LEAD_FORM_MEDIA_ENABLED is not exactly "true" (#1166).
// Every refusal wraps domain.ErrCreateConfigInvalid and is a PreflightRefusal, so PreflightCreate
// answers 400 and Dispatch fails the job before any Meta request. The client re-checks the imageUrl
// exclusion, the resolved thumbnail and the resolved MP4 (meta.ValidateVideoVariant).
func checkMetaVideoVariants(cfg metaConfig) error {
	for i, v := range cfg.Variants {
		id := strings.TrimSpace(v.VideoAssetID)
		if id == "" {
			continue
		}
		if os.Getenv(constants.EnvMetaVideoEnabled) != "true" {
			return metaCreativeOptionDisabled("variants[].videoAssetId", constants.EnvMetaVideoEnabled)
		}
		if _, err := uuid.Parse(id); err != nil {
			return domain.WrapPreflightRefusal(fmt.Errorf("%w: metaConfig.variants[%d].videoAssetId: %s is not a valid asset id", domain.ErrCreateConfigInvalid, i, domain.CallerValue(id)))
		}
		if strings.TrimSpace(v.ImageURL) != "" {
			return domain.WrapPreflightRefusal(fmt.Errorf("%w: metaConfig.variants[%d].videoAssetId: a video variant carries no imageUrl", domain.ErrCreateConfigInvalid, i))
		}
		// A stored image on a video variant is its thumbnail (#1031).
		if thumb := strings.TrimSpace(v.ImageAssetID); thumb != "" {
			if os.Getenv(constants.EnvMetaVideoThumbnailEnabled) != "true" {
				return metaCreativeOptionDisabled("variants[].imageAssetId on a video variant", constants.EnvMetaVideoThumbnailEnabled)
			}
			if _, err := uuid.Parse(thumb); err != nil {
				return domain.WrapPreflightRefusal(fmt.Errorf("%w: metaConfig.variants[%d].imageAssetId: %s is not a valid asset id", domain.ErrCreateConfigInvalid, i, domain.CallerValue(thumb)))
			}
		}
		if strings.TrimSpace(cfg.LeadFormID) != "" && os.Getenv(constants.EnvMetaLeadFormMediaEnabled) != "true" {
			return metaCreativeOptionDisabled("variants[].videoAssetId with leadFormId", constants.EnvMetaLeadFormMediaEnabled)
		}
	}
	return nil
}

// checkMetaFormat refuses a metaConfig.format the create cannot build (#550 gap 10): any value but
// blank or single while META_CAROUSEL_ENABLED is not exactly "true" (read per call), a value other
// than single or carousel, a carousel on a leadFormId create while META_LEAD_FORM_MEDIA_ENABLED is not
// exactly "true" (#1166) or with a card meta.CheckCarouselLeadForm refuses, and a carousel whose
// variants are not 2-10 cards with one message (meta.ValidateCarousel), or include a video while
// META_CAROUSEL_VIDEO_ENABLED is not exactly "true" (#1144; the video's own gates and rules are
// checkMetaVideoVariants'), after a linkUrl checkMetaCardLinks refuses. A boost is checkMetaBoost's. A blank format is single. The client re-checks all but the gate.
func checkMetaFormat(cfg metaConfig) error {
	if boost, err := checkMetaBoost(cfg); boost || err != nil {
		return err
	}
	if err := checkMetaCardLinks(cfg); err != nil {
		return err
	}
	// The gate comes first, so that while it is off no message advertises carousel as a valid
	// value: any format other than blank or single is refused as the disabled option.
	if v := strings.ToLower(strings.TrimSpace(cfg.Format)); v != "" && v != meta.FormatSingle &&
		os.Getenv(constants.EnvMetaCarouselEnabled) != "true" {
		return metaCreativeOptionDisabled("format", constants.EnvMetaCarouselEnabled)
	}
	format, err := meta.NormalizeFormat(cfg.Format)
	if err != nil || format != meta.FormatCarousel {
		return err
	}
	if strings.TrimSpace(cfg.LeadFormID) != "" && os.Getenv(constants.EnvMetaLeadFormMediaEnabled) != "true" {
		return metaCreativeOptionDisabled("leadFormId in a carousel", constants.EnvMetaLeadFormMediaEnabled)
	}
	if err := meta.CheckCarouselLeadForm(cfg.LeadFormID, cfg.Variants); err != nil {
		return err
	}
	if os.Getenv(constants.EnvMetaCarouselVideoEnabled) != "true" &&
		slices.ContainsFunc(cfg.Variants, func(v meta.AdVariant) bool { return strings.TrimSpace(v.VideoAssetID) != "" }) {
		return metaCreativeOptionDisabled("variants[].videoAssetId in a carousel", constants.EnvMetaCarouselVideoEnabled)
	}
	return meta.ValidateCarousel(cfg.Variants)
}

// checkMetaCardLinks refuses a variant's linkUrl (#1032) while META_CAROUSEL_CARD_LINKS_ENABLED or
// META_CAROUSEL_ENABLED is not exactly "true" (read per call), so that no message advertises carousel
// while carousels are off, and otherwise one meta.CheckCardLinks refuses. An unknown format is left to
// checkMetaFormat.
func checkMetaCardLinks(cfg metaConfig) error {
	if !slices.ContainsFunc(cfg.Variants, func(v meta.AdVariant) bool { return strings.TrimSpace(v.LinkURL) != "" }) {
		return nil
	}
	if os.Getenv(constants.EnvMetaCarouselCardLinksEnabled) != "true" {
		return metaCreativeOptionDisabled("variants[].linkUrl", constants.EnvMetaCarouselCardLinksEnabled)
	}
	if os.Getenv(constants.EnvMetaCarouselEnabled) != "true" {
		return metaCreativeOptionDisabled("variants[].linkUrl", constants.EnvMetaCarouselEnabled)
	}
	if _, err := meta.NormalizeFormat(cfg.Format); err != nil {
		return nil
	}
	return meta.CheckCardLinks(cfg.Format, cfg.Variants)
}

// metaRequestedAds is the number of ads a create asks for: one per variant and ad set (#1161), or one for a
// carousel, a boost or a dynamic creative.
func metaRequestedAds(cfg metaConfig) int {
	if cfg.DynamicCreative != nil {
		return 1
	}
	if f, err := meta.NormalizeFormat(cfg.Format); err == nil && f != meta.FormatSingle {
		return 1
	}
	return len(cfg.Variants) * max(1, len(cfg.AdSets))
}

// metaTargetingEnabled reports whether this deployment opted in to metaConfig.targeting (#550).
// Read per call, like googleAdsDisplayAudiencesEnabled; only the exact value "true" enables it.
func metaTargetingEnabled() bool {
	return os.Getenv(constants.EnvMetaAudienceTargetingEnabled) == "true"
}

// checkMetaTargeting refuses a metaConfig.targeting the create cannot send: a field whose
// deployment flag is off, and otherwise a block meta.NormalizeAudienceTargeting refuses. Each later
// field (locales, devicePlatforms, interests, regions and cities, behaviors and workPositions, userOs, zips with the excluded locations and cityRadius, geoMarkets, customLocations, and narrow, whose lists also need the flags of the lists they are named after) has its own flag; META_AUDIENCE_TARGETING_ENABLED gates the six audience fields
// and any block that sets none of the later ones, an empty block included, as it did before. A
// desktop-only device list is also checked against the placements (meta.CheckDevicePlacements), and
// a userOs list against the devices and the objective (meta.CheckUserOS).
// Every refusal is a domain.PreflightRefusal, so PreflightCreate answers it with a 400 before any
// job exists and Dispatch fails the job before any Meta request.
func checkMetaTargeting(t *meta.AudienceTargeting, placements meta.Placement, objective string) error {
	if t == nil {
		return nil
	}
	ownFlag := false
	if len(t.Locales) > 0 {
		if os.Getenv(constants.EnvMetaLocaleTargetingEnabled) != "true" {
			return metaCreativeOptionDisabled("targeting.locales", constants.EnvMetaLocaleTargetingEnabled)
		}
		ownFlag = true
	}
	if len(t.DevicePlatforms) > 0 {
		if os.Getenv(constants.EnvMetaDeviceTargetingEnabled) != "true" {
			return metaCreativeOptionDisabled("targeting.devicePlatforms", constants.EnvMetaDeviceTargetingEnabled)
		}
		ownFlag = true
	}
	interests, behaviors, workPositions := len(t.Interests), len(t.Behaviors), len(t.WorkPositions)
	if len(t.Narrow) > 0 {
		if os.Getenv(constants.EnvMetaNarrowTargetingEnabled) != "true" {
			return metaCreativeOptionDisabled("targeting.narrow", constants.EnvMetaNarrowTargetingEnabled)
		}
		ownFlag = true
		for _, g := range t.Narrow {
			interests, behaviors, workPositions = interests+len(g.Interests), behaviors+len(g.Behaviors), workPositions+len(g.WorkPositions)
		}
	}
	if interests > 0 {
		if os.Getenv(constants.EnvMetaInterestTargetingEnabled) != "true" {
			return metaCreativeOptionDisabled("targeting.interests", constants.EnvMetaInterestTargetingEnabled)
		}
		ownFlag = true
	}
	if len(t.UserOS) > 0 {
		if os.Getenv(constants.EnvMetaOSTargetingEnabled) != "true" {
			return metaCreativeOptionDisabled("targeting.userOs", constants.EnvMetaOSTargetingEnabled)
		}
		ownFlag = true
	}
	for _, detailed := range []struct {
		field string
		n     int
	}{{"targeting.behaviors", behaviors}, {"targeting.workPositions", workPositions}} {
		if detailed.n == 0 {
			continue
		}
		if os.Getenv(constants.EnvMetaBehaviorTargetingEnabled) != "true" {
			return metaCreativeOptionDisabled(detailed.field, constants.EnvMetaBehaviorTargetingEnabled)
		}
		ownFlag = true
	}
	for _, geo := range []struct {
		field string
		n     int
	}{{"targeting.regions", len(t.Regions)}, {"targeting.cities", len(t.Cities)}} {
		if geo.n == 0 {
			continue
		}
		if os.Getenv(constants.EnvMetaRegionTargetingEnabled) != "true" {
			return metaCreativeOptionDisabled(geo.field, constants.EnvMetaRegionTargetingEnabled)
		}
		ownFlag = true
	}
	cityRadius := 0
	if t.CityRadius != nil {
		cityRadius = 1
	}
	for _, geo := range []struct {
		field string
		n     int
	}{{"targeting.zips", len(t.Zips)}, {"targeting.excludedRegions", len(t.ExcludedRegions)}, {"targeting.excludedCities", len(t.ExcludedCities)}, {"targeting.cityRadius", cityRadius}} {
		if geo.n == 0 {
			continue
		}
		if os.Getenv(constants.EnvMetaLocationOptionsEnabled) != "true" {
			return metaCreativeOptionDisabled(geo.field, constants.EnvMetaLocationOptionsEnabled)
		}
		ownFlag = true
	}
	if len(t.GeoMarkets) > 0 {
		if os.Getenv(constants.EnvMetaGeoMarketTargetingEnabled) != "true" {
			return metaCreativeOptionDisabled("targeting.geoMarkets", constants.EnvMetaGeoMarketTargetingEnabled)
		}
		ownFlag = true
	}
	if len(t.CustomLocations) > 0 {
		if os.Getenv(constants.EnvMetaPointRadiusEnabled) != "true" {
			return metaCreativeOptionDisabled("targeting.customLocations", constants.EnvMetaPointRadiusEnabled)
		}
		ownFlag = true
	}
	if (!ownFlag || t.HasAudienceFields()) && !metaTargetingEnabled() {
		return domain.WrapPreflightRefusal(fmt.Errorf("%w: metaConfig.targeting is disabled on this deployment (%s is not \"true\"); omit targeting, or ask an operator to set %s to \"true\"",
			domain.ErrCreateConfigInvalid, constants.EnvMetaAudienceTargetingEnabled, constants.EnvMetaAudienceTargetingEnabled))
	}
	normalized, err := meta.NormalizeAudienceTargeting(t)
	if err != nil {
		return err
	}
	if err := meta.CheckDevicePlacements(normalized, placements); err != nil {
		return err
	}
	return meta.CheckUserOS(normalized, objective)
}

// creativeAssetReader is the ONE creative-asset operation this dispatcher needs: read a
// stored asset's bytes. It deliberately does not embed domain.CreativeAssetRepository —
// the dispatcher must be able to READ an asset, never to create one. Least privilege,
// exactly as the HubSpot dispatcher's audienceReader narrows the audience repository.
type creativeAssetReader interface {
	GetAsset(ctx context.Context, projectID, briefID, assetID string) (*model.CreativeAsset, error)
	// GetAssetSize prices an asset before it is loaded, so the aggregate reservation can be
	// taken BEFORE the blob is materialised. Reserving afterwards bounds nothing: the memory
	// is already resident by the time the semaphore is consulted.
	GetAssetSize(ctx context.Context, projectID, briefID, assetID string) (int64, error)
}

// MetaDispatcher creates Meta (Facebook/Instagram) campaigns for the orchestrator.
type MetaDispatcher struct {
	creds *credsSource
	// creatives resolves a variant's imageAssetId / videoAssetId (#550) to bytes at dispatch. Bound by
	// registerDispatchers on the live and cold-start paths; nil in the direct-construction
	// tests that create no image-by-asset variants, where it is never read
	// (resolveVariantAssets touches it only for a variant that references an asset).
	creatives creativeAssetReader
	// assets bounds the creative-asset bytes CONCURRENT dispatches may hold. Bound by
	// registerDispatchers alongside creatives; nil in direct-construction tests, where it
	// reserves nothing (see AssetReserver). Without it maxVariantAssetBytes caps one
	// dispatch while five run at once — the aggregate this closes.
	assets *AssetReserver
	// clients caches the built *meta.Client per connection, exactly as RedditDispatcher and
	// MicrosoftDispatcher do. Wired by LFXV2-3033.
	//
	// The benefit here is ALLOCATION, not a saved token round-trip, and saying so precisely
	// matters: Meta is handed an already-minted bearer token and performs NO exchange at
	// construction, so unlike Google Ads/Reddit/Microsoft there is no token endpoint to count.
	// That is why the wiring test asserts client IDENTITY rather than a token hit count.
	//
	// Sharing one instance across concurrent callers is safe for this client specifically: every
	// field of meta.Client is written once at construction (NewClient plus its Options) and is
	// read-only thereafter — there is no token cache, no in-flight refresh handle, and no method
	// stores per-call state on the receiver. It is therefore immutable once built, which is a
	// STRONGER property than the mutex-guarded safety Reddit and Microsoft rely on.
	clients *clientCache
	// targetingSearch caches Targeting Search answers (#550, meta_targeting_search.go), built on
	// first use by searchCache.
	targetingSearch     *metaTargetingCache
	targetingSearchOnce sync.Once
	opts                []meta.Option
	// settingsNow is the settings readback's ReadAt clock; nil means the wall clock. A field only so
	// tests can pin it.
	settingsNow func() time.Time
}

// NewMetaDispatcher builds the adapter from the connection repo + encryptor. The
// creative-asset read path is bound separately via SetCreativeAssetRepo (see
// BriefService.SetCreativeAssetRepo for the same opt-in shape), so the existing
// direct-construction tests that create no asset-backed variants stay unchanged.
func NewMetaDispatcher(repo connReader, enc domain.Encryptor, opts ...meta.Option) *MetaDispatcher {
	return &MetaDispatcher{creds: newCredsSource(repo, enc), clients: newClientCache(), opts: opts}
}

// SetCreativeAssetRepo binds the creative-asset read path so image-referencing variants
// resolve to bytes at dispatch. registerDispatchers calls it once at construction, before
// the dispatcher is shared with the orchestrator, so no lock guards it (unlike
// BriefService, which late-binds across a cold start). A nil argument is ignored —
// mirroring BriefService.SetCreativeAssetRepo — leaving the dispatcher image-less rather
// than storing a typed-nil that would panic when a variant referenced an asset.
func (d *MetaDispatcher) SetCreativeAssetRepo(r creativeAssetReader) {
	if r == nil {
		return
	}
	d.creatives = r
}

// SetAssetReserver late-binds the PROCESS-WIDE creative-asset memory budget, mirroring
// SetCreativeAssetRepo's opt-in shape. A nil reserver reserves nothing, so the
// direct-construction tests are unaffected.
func (d *MetaDispatcher) SetAssetReserver(a *AssetReserver) {
	if a == nil {
		return
	}
	d.assets = a
}

// AssetReserverIsSet reports whether the aggregate asset budget was bound.
//
// Exported for exactly the reason CreativeAssetRepoIsSet is: the container's wiring tests
// construct dispatchers with all-nil arguments, so deleting registerDispatchers' bind
// COMPILES and leaves the suite green while production loses the aggregate bound. Only an
// assertion on the bound state itself holds the wiring.
func (d *MetaDispatcher) AssetReserverIsSet() bool {
	return d.assets != nil
}

// SharesAssetReserver reports whether this dispatcher charges exactly a. Exported for the
// container test that proves Meta is on the container's ONE budget rather than a second one:
// a dispatcher left on a second reserver still reads as AssetReserverIsSet.
func (d *MetaDispatcher) SharesAssetReserver(a *AssetReserver) bool {
	return a != nil && d.assets == a
}

// CreativeAssetRepoIsSet reports whether the creative-asset read path was bound.
// Exported ONLY so the container's wiring tests can assert the binding directly, for
// exactly the reason BriefService.CreativeAssetRepoIsSet is (see
// internal/service/creative_asset.go): the container tests construct dispatchers with
// all-nil arguments, so deleting registerDispatchers' SetCreativeAssetRepo call
// COMPILES and leaves the whole suite green — while every asset-backed production
// dispatch fails with "the creative-asset store is not configured", i.e. no ad at all
// for a brief whose creative was uploaded successfully.
//
// An error-based assertion cannot close this gap: a dispatcher that was never bound
// and one bound to a repo that cannot find the asset both fail the variant, and the
// no-database container legitimately produces the unbound state. Only asking the
// dispatcher directly distinguishes wired from unwired.
func (d *MetaDispatcher) CreativeAssetRepoIsSet() bool { return d.creatives != nil }

// maxVariantAssetBytes bounds the total DISTINCT creative-asset bytes one dispatch may
// hold in memory at once.
//
// It is aligned with the caps PR #170 already established rather than inventing a third
// scheme. Those are all derived from ONE number — the 30 MiB per-asset ceiling enforced on
// the upload (internal/service's maxCreativeStoredBytes, itself set at Meta's documented
// single-image maximum; the design's MaxLength(41943040) is that same ceiling expressed in
// base64 CHARACTERS, which is the unit the wire schema measures): constants.MaxRequestBodyBytes
// is 42 MiB (one 30 MiB image base64-expanded by 4/3, plus envelope) and the decode budget is
// 80 MiB. This is the same ceiling applied to the one code path that holds SEVERAL assets
// simultaneously.
//
// 240 MiB is EIGHT maximum-size (30 MiB) assets. Justified against a legitimate campaign:
// real Meta creatives are nothing like 30 MiB — Meta's own recommended feed image is
// 1936x1936, which is a few hundred KiB as PNG or JPEG, so 240 MiB is several hundred
// realistic creatives. A/B tests in this service run a handful of variants, not hundreds,
// and a campaign that genuinely needs more distinct artwork than this is better split than
// dispatched as one job. The bound therefore refuses only configs that are already
// pathological, while capping what a single dispatch can allocate at a fixed, modest
// multiple of the largest thing the upload contract admits.
//
// Deduplication (below) is what makes the bound meaningful: without it the SAME asset id
// repeated N times would charge N times over, so the cheapest attack would exhaust the
// budget using one stored image.
//
// The bound is on bytes RETAINED and the peak IS this value. It used to be this value plus one
// maximum-size asset, because the ceiling was checked only after GetAsset had already
// materialised the tripping blob; resolveVariantAssets now prices each asset with GetAssetSize
// first, so the asset that crosses the ceiling is refused on its size and never loaded.
//
// IT BOUNDS ONE DISPATCH ONLY. The aggregate across concurrent dispatches is
// MaxConcurrentVariantAssetBytes below; this constant said nothing about how many dispatches
// run at once, and five of them did.
const maxVariantAssetBytes int64 = 240 << 20 // 240 MiB = 8 maximum-size (30 MiB) assets

// MaxConcurrentVariantAssetBytes is the total creative-asset memory ALL concurrent dispatches
// may hold at once, the aggregate companion to maxVariantAssetBytes.
//
// THE DEFECT IT CLOSES. maxParallelDispatch (internal/service/orchestrator.go) is 5, and that
// semaphore is process-wide across all jobs with NO per-provider partition, so every slot can be
// a Meta dispatch. Five at the per-dispatch peak is 5 x 270 MiB = 1.32 GiB against a 512 MiB
// pod — 2.6x. It does not take the worst case: TWO asset-heavy dispatches already exceed the
// pod before multipart copies and ordinary process memory.
//
// WHY IT EQUALS maxVariantAssetBytes RATHER THAN A SMALLER NUMBER THAT MAKES 5 FIT. Sizing this
// to satisfy the five-way arithmetic would put it below the per-dispatch cap, and then a single
// config carrying eight maximum-size assets — legal today, and accepted by the per-dispatch
// ceiling — could never acquire and would be refused. A bound that meets its arithmetic by
// rejecting work the contract accepts is not a fix; it is the same error shape as pricing a
// permit so cheaply that nothing legal fits, which this service has already made once.
//
// Equal to the per-dispatch cap is the SMALLEST value that refuses no legal config: exactly one
// maximum-size dispatch fits, and every smaller one shares the remainder — the same "priced for
// the worst legal input, shared by everything smaller" shape as the upload and decode budgets.
// What it removes is the MULTIPLIER, which is where the 2.6x came from:
//
//	before: 5 x (240 MiB + 30 MiB materialised) = 1.32 GiB = 2.6x the pod
//	after:      240 MiB                         =  240 MiB = 47% of the pod
//
// It is NOT derived from PodMemoryLimitBytes the way the upload and decode budgets are, and that
// is deliberate: those bound HTTP-request memory and are sized as fractions of the pod, while
// this one is pinned to the per-dispatch contract because the binding constraint is "one legal
// dispatch must always fit", not a share of the pod. Lowering maxVariantAssetBytes lowers this
// in step, which is the intended coupling.
const MaxConcurrentVariantAssetBytes int64 = maxVariantAssetBytes

// VariantAssetReserveWait bounds how long a dispatch waits for asset budget before it is
// refused.
//
// Longer than the HTTP-side admission waits (250ms) because the trade is different: a dispatch is
// a background job with no client on a socket, so a short wait buys nothing and a queued dispatch
// is cheaper than a failed one. It is bounded rather than open-ended so a dispatch cannot sit
// behind another's assets indefinitely — without it, providerCallTimeout would be the only thing
// ending the wait, and it would spend that whole budget queueing instead of dispatching.
const VariantAssetReserveWait = 30 * time.Second

// maxAssetIDInError bounds how much of a REJECTED imageAssetId is quoted back; the bound is
// now enforced by domain.CallerValue (issue #208), which replaced this package's
// safeAssetIDForError and additionally withholds URL-, query- and token-shaped values. A valid
// id is a 36-character UUID, so this is generous for anything legitimate while keeping a
// malformed value short enough to stay readable. Deliberately well under
// errSummaryMaxRunes (200) so this value cannot by itself consume an error summary and
// push the surrounding wording — which says WHICH variant and WHAT is wrong — out of the
// truncation window.
const maxAssetIDInError = 64

// resolveVariantAssets loads each variant's referenced image (imageAssetId) or video
// (videoAssetId, #550 gap 9) into the bytes
// the Meta client uploads, returning a COPY so the caller's cfg.Variants — reused by
// campaignFromMeta for the degraded-count check and the config snapshot — is not mutated.
// The copy is for CALLER ISOLATION: those later readers must see the config the caller
// sent, not one this function rewrote. It is not what keeps bytes out of the persisted
// snapshot — meta.AdVariant.ImageBytes is tagged `json:"-"` (internal/platform/meta/
// client.go:2469), so resolved bytes never marshal into config_snapshot regardless.
// A variant referencing neither passes through unchanged (a link-only or by-URL creative).
//
// Every failure here is a caller/wiring error that MUST fail the dispatch BEFORE any
// upstream create — the sole call site wraps the returned error in notCreated so the
// (brief, platform) claim is RELEASED rather than stranded, and the resolution runs before
// meta.NewClient, so no Meta call is made. It is NOT a pre-credential boundary: Dispatch
// calls resolveMetaCredentials as its first statement, which loads, decrypts and decodes
// the stored token before this ever runs. The guarantee is pre-spend, not
// credential-avoidance:
//   - a malformed imageAssetId cannot reference a real asset, so it is rejected up front
//     rather than handed to the UUID primary-key lookup (which would raise an opaque
//     driver error);
//   - a nil repo with an image-referencing variant is a wiring defect (registerDispatchers
//     always binds it) — surfaced as a clear error, not a nil-panic;
//   - an asset absent for THIS brief (missing, or another brief's/project's) is ErrNotFound
//     from GetAsset's scoped lookup, reported as a bad reference.
//
// A bad asset must NOT fall through to a link-only ad: the caller asked for an image, and
// silently creating an imageless ad would spend budget on a creative nobody approved.
// It returns a RELEASE func, always non-nil, so `defer release()` at the call site is safe on
// every path.
//
// ON SUCCESS the reservation is NOT released here and the returned func owns it: the resolved
// bytes are handed back in the variant slice and the Meta client POSTs them to /adimages later
// in the same dispatch, so releasing at this function's return would free budget that is still
// occupied.
//
// ON FAILURE — any error, and any panic — this function releases everything it reserved before
// returning, and the returned func is a no-op. The caller therefore cannot leak by forgetting,
// and a caller that defers unconditionally cannot double-release either (releaseAll is
// idempotent). That asymmetry is deliberate: it used to be the caller's job on both paths, and
// the result was a leak on every error arm.
func (d *MetaDispatcher) resolveVariantAssets(ctx context.Context, brief *model.CampaignBrief, variants []meta.AdVariant) ([]meta.AdVariant, func(), error) {
	return d.resolveNamedAssets(ctx, brief, variants, "variant")
}

// resolveNamedAssets is resolveVariantAssets with the word its refusals call an entry by.
func (d *MetaDispatcher) resolveNamedAssets(ctx context.Context, brief *model.CampaignBrief, variants []meta.AdVariant, what string) ([]meta.AdVariant, func(), error) {
	out := make([]meta.AdVariant, len(variants))
	copy(out, variants)
	// Resolved assets are CACHED BY ID for the duration of this call, which is what makes
	// the memory bound hold. Nothing caps how many variants a config may carry, and each
	// asset may be 30 MiB (design/brief.go's MaxLength on the upload), so the earlier
	// version's one-read-and-one-30-MiB-buffer PER VARIANT was unbounded in both DB reads
	// and allocation — and the cheapest way to trigger it was the SAME asset id repeated,
	// which needs no extra stored data at all. De-duplication makes repetition free: N
	// variants naming one asset now cost one read and one buffer, and the ImageBytes slices
	// alias that single buffer (they are only ever read, never mutated — the meta client
	// copies them onto the wire).
	//
	// Cost is then bounded by the number of DISTINCT assets, so an aggregate ceiling is
	// still needed for a config naming many different ones. It is deliberately derived from
	// the caps PR #170 already set rather than being a third scheme: that PR bounds ONE
	// request at constants.MaxRequestBodyBytes (42 MiB) and one decode at 80 MiB, both
	// sized from the same 30 MiB per-asset ceiling. maxVariantAssetBytes applies the same
	// idea to the one place that holds SEVERAL assets at once.
	byID := make(map[string][]byte, len(out))
	mimeByID := make(map[string]string, len(out))
	var totalBytes int64

	// Per-asset reservations, released together. Collected rather than folded into one weight
	// because each is acquired separately (before its own load), and a weighted semaphore must
	// be released with exactly the weights it was acquired with — releasing a different total
	// silently corrupts its accounting rather than failing.
	//
	// THE RELEASE IS STRUCTURAL, not a thing each return statement must remember.
	//
	// The previous shape returned releaseAll from every arm and relied on the author of each
	// return — and on the CALLER's defer — to hand it back. That leaked twice over: two arms
	// returned a no-op instead, and the caller's `defer releaseAssets()` sat BELOW its error
	// check, so it never ran on failure at all. Both are the same bug, which is that a
	// correctness property was spread across every exit rather than expressed once.
	//
	// The defer below owns it instead. On ANY error return — including ones added later, and
	// including a panic — it unwinds every reservation taken so far. On success it does nothing
	// and the caller receives the releaser, because the resolved bytes outlive this call: they
	// go back in the variant slice and the Meta client POSTs them to /adimages later in the same
	// dispatch. That is the one case the caller must still own, and it is now the ONLY one.
	var releases []func()
	releaseAll := func() {
		for _, rel := range releases {
			rel()
		}
		releases = nil
	}
	//
	// The flag asks "did this function hand the reservation to the caller", NOT "did it fail",
	// and the difference is the panic path. An `if err != nil` defer (which needs a named error
	// return) skips the release on a PANIC, because err is nil there too — and a panic is the
	// one exit a defer exists to cover in the first place. A flag set immediately before the
	// single successful return covers every other exit as a side effect: any return that is not
	// that one, existing or added later, unwinds.
	succeeded := false
	defer func() {
		if !succeeded {
			releaseAll()
		}
	}()
	// resolveSlot resolves one variant slot into data and mime: the image (imageAssetId), the Stories
	// image (storyImageAssetId, #1167) or, since #550 gap 9, the video (videoAssetId). All share the
	// dedupe cache and the reservation; each slot refuses an asset of the other kind before anything is
	// created.
	resolveSlot := func(i int, raw string, video bool, data *[]byte, mime *string) error {
		assetID := strings.TrimSpace(raw)
		if assetID == "" {
			return nil
		}
		parsed, perr := uuid.Parse(assetID)
		if perr != nil {
			return domain.PreflightRefusalf("meta %s %d references creative asset %s, which is not a valid asset id", what, i+1, domain.CallerValue(assetID))
		}
		// CANONICALIZE before the id is used as a cache key or a lookup value.
		//
		// uuid.Parse accepts four spellings of the SAME uuid — canonical, braced
		// ({...}), URN (urn:uuid:...) and unhyphenated — so the caller's raw spelling is
		// not a stable identity. Keying the cache on it would let a config reference one
		// asset through several valid aliases and defeat the dedupe entirely: each alias
		// would miss the map, read the row again, retain another buffer, and be charged
		// against the aggregate budget again. That is the exact unbounded case the dedupe
		// exists to prevent, reachable with no extra stored data — and it would eventually
		// refuse a legitimate config with a false "distinct creative assets" rejection
		// naming assets that are not distinct.
		//
		// The canonical form is also what the lookup should carry: the stored primary key
		// is a uuid column, so a braced or URN spelling is this service's spelling
		// problem, not a different asset.
		assetID = parsed.String()
		if b, seen := byID[assetID]; seen {
			// Already resolved for an earlier variant: no second read, no second buffer,
			// and no second charge against the aggregate budget.
			if err := checkMetaSlotMime(what, i, assetID, mimeByID[assetID], video); err != nil {
				return err
			}
			*data, *mime = b, mimeByID[assetID]
			return nil
		}
		if d.creatives == nil {
			return domain.PreflightRefusalf("meta %s %d references creative asset %s but the creative-asset store is not configured", what, i+1, assetID)
		}
		// PRICE THE ASSET BEFORE LOADING IT.
		//
		// This read costs one BIGINT and no BYTEA. It exists because the aggregate reservation
		// has to be taken BEFORE the blob is resident — charging afterwards bounds nothing, since
		// every concurrent dispatch would already be holding its full allowance by the time it
		// blocked on the semaphore. That was a real defect in the first version of this bound.
		size, serr := d.creatives.GetAssetSize(ctx, brief.ProjectID, brief.ID, assetID)
		if serr != nil {
			if errors.Is(serr, domain.ErrNotFound) {
				return domain.PreflightRefusalf("meta %s %d references creative asset %s, which does not exist for this brief", what, i+1, assetID)
			}
			return fmt.Errorf("meta %s %d: size creative asset %s: %w", what, i+1, assetID, serr)
		}

		// The PER-DISPATCH ceiling, now also applied before the read rather than after it. The
		// asset that trips the ceiling is no longer materialised first, so the old
		// "peak is the cap plus one asset" overshoot is gone.
		totalBytes += size
		if totalBytes > maxVariantAssetBytes {
			return domain.PreflightRefusalf("meta %ss reference more than %d bytes of distinct creative assets (%d bytes at %s %d); split the campaign or reuse fewer assets",
				what, maxVariantAssetBytes, totalBytes, what, i+1)
		}

		// AGGREGATE reservation for THIS asset, taken before it is loaded. Charged incrementally
		// rather than once at the end for exactly the ordering reason above.
		relOne, ok := d.assets.reserve(ctx, size)
		if !ok {
			return domain.WrapPreflightRefusal(&assetCapacityError{totalBytes: totalBytes})
		}
		releases = append(releases, relOne)

		asset, gerr := d.creatives.GetAsset(ctx, brief.ProjectID, brief.ID, assetID)
		if gerr != nil {
			if errors.Is(gerr, domain.ErrNotFound) {
				return domain.PreflightRefusalf("meta %s %d references creative asset %s, which does not exist for this brief", what, i+1, assetID)
			}
			return fmt.Errorf("meta %s %d: load creative asset %s: %w", what, i+1, assetID, gerr)
		}
		// The reservation was priced from byte_size; the CHECK on that column
		// (migration 000029) ties it to octet_length(bytes), so the two agree by construction.
		// A mismatch would mean the row violates its own constraint, which is a data defect
		// rather than something to silently re-charge for.
		_ = size
		// A resolved asset that carries no bytes cannot become a creative. Refuse rather
		// than proceed: leaving ImageBytes empty here would build a LINK-ONLY ad for a
		// variant that asked for an image — a silent downgrade that spends money.
		if len(asset.Bytes) == 0 {
			kind := "image"
			if video {
				kind = "video"
			}
			return domain.PreflightRefusalf("meta %s %d references creative asset %s, which has no stored %s bytes", what, i+1, assetID, kind)
		}
		if err := checkMetaSlotMime(what, i, assetID, asset.MimeType, video); err != nil {
			return err
		}
		byID[assetID] = asset.Bytes
		mimeByID[assetID] = asset.MimeType
		*data, *mime = asset.Bytes, asset.MimeType
		return nil
	}
	for i := range out {
		if err := resolveSlot(i, out[i].ImageAssetID, false, &out[i].ImageBytes, &out[i].ImageMIME); err != nil {
			return nil, func() {}, err
		}
		if err := resolveSlot(i, out[i].StoryImageAssetID, false, &out[i].StoryImageBytes, &out[i].StoryImageMIME); err != nil {
			return nil, func() {}, err
		}
		if err := resolveSlot(i, out[i].VideoAssetID, true, &out[i].VideoBytes, &out[i].VideoMIME); err != nil {
			return nil, func() {}, err
		}
	}
	// Every asset was reserved BEFORE it was loaded, so by here the aggregate budget already
	// accounts for exactly what this dispatch holds. releaseAll returns all of it at once.
	//
	// A config with no asset-backed variants took no reservation at all, so releaseAll is a
	// no-op over an empty slice — such a dispatch never queues behind one that holds assets.
	// Hand the reservation to the caller: the resolved bytes outlive this call, so the deferred
	// unwind above must NOT fire.
	succeeded = true
	return out, releaseAll, nil
}

// checkMetaSlotMime refuses an asset in the wrong slot before anything is created: anything but
// an image — a video (model.MimeTypeMP4) or a PDF document (#665) — named as a variant's image, or
// anything but a video named as its video (#550 gap 9).
func checkMetaSlotMime(what string, i int, assetID, mime string, video bool) error {
	if video && mime != model.MimeTypeMP4 {
		return domain.PreflightRefusalf("meta %s %d references creative asset %s as its video, but it is not an MP4 video", what, i+1, assetID)
	}
	if !video && !model.IsImageMimeType(mime) {
		return domain.PreflightRefusalf("meta %s %d references creative asset %s, which is %s, not an image", what, i+1, assetID, model.AssetKindPhrase(mime))
	}
	return nil
}

// resolveMetaCredentials fetches the project's Meta connection and validates it is usable
// for ANY Meta operation — active status, decodable credentials, non-empty access token —
// tagging each defect with domain.ErrConnectionNotUsable plus a reason sentinel. The pattern —
// named returns, defer systemScoped, a reason sentinel under ErrConnectionNotUsable — ORIGINATES
// in Google Ads' validateGoogleAdsCredentials; resolveRedditClient adopted it from there and
// says so, and is the nearest sibling to read alongside this one. Cite the origin rather than
// the sibling: which adapter you copy from is a detail, which one DEFINES the shape is not.
// It deliberately does NOT check account_id: only Dispatch needs it (a
// campaign create builds Graph paths as /{accountID}/campaigns etc. — see
// internal/platform/meta/client.go's AccountID checks ahead of CreateCampaign). ToggleStatus
// and ReadMetrics target an existing campaign by id (POST /{campaignID}, GET
// /{campaignID}/insights) and never read AccountConfig.AccountID at all, so requiring one
// there would refuse a perfectly servable pause/metrics-read on a connection whose account
// selection was later cleared via PUT.
//
// resolveCreds selects the credential entry point: d.creds.resolve for creation and discovery
// (both governed by the forced-system flag) and d.creds.existingResolver(...) for an operation
// on an already-created campaign, which resolves the account that campaign was CREATED under
// — the project's, or the LF system one when the flag governed its creation (see
// resolveExisting). Passed in rather than inferred, because only the caller knows whether it
// holds a campaign, and only it can read that campaign's recorded creation account.
func (d *MetaDispatcher) resolveMetaCredentials(ctx context.Context, projectID string, platform model.Provider, resolveCreds credsResolver) (res *resolved, creds metaCreds, err error) {
	res, err = resolveCreds(ctx, projectID, platform)
	if err != nil {
		return nil, metaCreds{}, err
	}
	// The defer closes over `conn`, NOT the named return `res`. Every not-usable return
	// below sets res to nil before the defer runs, and systemScoped is a no-op on a nil
	// receiver — so reading the named return here would silently drop the system-row
	// attribution from exactly the errors that need it, on every caller: dispatch, toggle,
	// metrics and discovery alike. Failing open like that is the whole defect systemScoped
	// exists to prevent, and it leaves no trace, because the error is still correct in
	// every other respect. Bind the resolved connection once and read that.
	conn := res
	defer func() { err = conn.systemScoped(err) }()
	if res.status != model.StatusActive {
		return nil, metaCreds{}, fmt.Errorf("%w: %w: meta connection for project %s is %s, not active",
			domain.ErrConnectionNotUsable, domain.ErrConnectionInactive, projectID, res.status)
	}
	if uerr := json.Unmarshal(res.plaintext, &creds); uerr != nil {
		// The cause is DROPPED, not wrapped. It is the only value here derived from the
		// DECRYPTED credential blob, and encoding/json quotes its input in
		// *json.SyntaxError / *json.UnmarshalTypeError. Today's stdlib happens not to quote
		// the offending bytes for a struct of string fields — it reports "invalid character
		// 'T' after object key:value pair", not the input — but that is a behaviour, not a
		// documented guarantee, and it does not hold for every field type: a number decoded
		// into a numeric field appears in the message verbatim. Dropping the cause removes
		// the whole class rather than resting on a property of the stdlib nobody here
		// controls, and it costs nothing, because the sentinel already names the only thing
		// an operator can act on: this connection's stored credential has to be re-entered.
		// The project id below is not plaintext-derived and stays. Matches
		// resolveRedditClient's decode error. This reaches the discovery handler too, which
		// logs it and describes the not-usable arm to the caller.
		return nil, metaCreds{}, fmt.Errorf("%w: %w: meta credentials for project %s are not valid JSON",
			domain.ErrConnectionNotUsable, domain.ErrCredentialsUndecodable, projectID)
	}
	if strings.TrimSpace(creds.AccessToken) == "" {
		return nil, metaCreds{}, fmt.Errorf("%w: %w: meta credentials are incomplete (need accessToken)",
			domain.ErrConnectionNotUsable, domain.ErrCredentialsIncomplete)
	}
	return res, creds, nil
}

// requireMetaAccountID returns res.accountID trimmed, or — when it is empty — an error
// naming the missing choice: domain.ErrAccountNotSelected alongside
// domain.ErrConnectionNotUsable, which unusableConnectionReason reports as
// "account_not_selected". That pair is a CLASSIFICATION, not a status code, and the reason
// token reaches an operator through the LOG and, since issue #208, through the job result.
// Be precise about this: the only caller is Dispatch, which is queued work, and
// dispatchPlatform reports a dispatcher error in the job result only by CLASSIFICATION
// (DispatchFailureMessage, internal/service/dispatch_failure.go) — here "this project's
// meta-ads connection cannot be used as configured (reason: account_not_selected)". The error's
// own text never reaches the caller.
//
// The same sentinels DO drive a synchronous 409 (internal/service/brief.go) — which is why
// they are used rather than a bespoke error — but only from the status toggle and metrics
// read, and only for providers whose toggle/metrics need an account id. Meta's do not (they
// target the campaign node by id), so for Meta this sentinel has no synchronous call site at
// all today. Its value is that the fixed-vocabulary reason token identifies the missing
// choice in the dispatch-failure log line instead of leaving an unclassified error there.
//
// An account-id-less connection (the credentials-only bootstrap state — see
// MetaAdsConnectionConfig in design/connection.go) can create no campaign, and this refuses
// it HERE, before an empty AccountConfig.AccountID can reach the Meta client and fail
// opaquely with a malformed "//campaigns" request instead of a reason naming the fix.
// ToggleStatus and ReadMetrics do not call this — see resolveMetaCredentials for why.
func requireMetaAccountID(res *resolved, projectID string) (string, error) {
	accountID := strings.TrimSpace(res.accountID)
	if accountID == "" {
		return "", res.systemScoped(fmt.Errorf("%w: %w: meta connection for project %s has no account id selected",
			domain.ErrConnectionNotUsable, domain.ErrAccountNotSelected, projectID))
	}
	return accountID, nil
}

// requireMetaManagedAccount proves the caller-supplied accountID is the one the resolved
// connection is bound to: this project's own, or the LF system row when the monitor fell back
// to it (#615, resolveMetaMonitorClient). It layers the mismatch check onto requireMetaAccountID rather
// than repeating its empty-account handling, so the two paths cannot drift.
//
// A connection stores exactly one account: `account_id TEXT NOT NULL` on every provider
// table, with one LIVE row per project — a unique index on `(project_id)` partial to
// `WHERE status <> 'deleted'` (migration 000001, the sole authority). So a request naming
// any OTHER account is a request mismatch and must not be served. Mirrors reddit.go's resolveMonitorClient.
//
// The monitor's credential rule is NOT a substitute: that is about whose CREDENTIAL is
// used, this is about which ACCOUNT the request named. A project with its own active
// connection passes the fallback check and can still name another project's account.
//
// DEFENSIVE, not a live exposure. Meta is one shared ad account across foundations today,
// so there is no second account for a project to cross into and no caller this refuses that
// would otherwise have succeeded: a project's stored account_id IS the shared account, so a
// legitimate request matches it. (docs/architecture.md's "Account Tenancy" and "Current
// Platform Accounts" tables are the authority for this and list Meta as shared.)
//
// It is carried anyway because the check costs one comparison and is the only thing standing
// between a shared-account read and a per-project one if Meta ever moves to an account per
// foundation. If that never happens, this guard never fires. What it must NOT become is a
// refusal of a legitimate shared-account read — which is why the permitted path is pinned by
// a test arm that asserts the request reaches Meta with the stored account.
func requireMetaManagedAccount(res *resolved, projectID, accountID string) (string, error) {
	stored, err := requireMetaAccountID(res, projectID)
	if err != nil {
		return "", err
	}
	want := strings.TrimSpace(accountID)
	// Compared through matchesAccount, not by raw equality: Meta ids come in two
	// equivalent forms and this service already treats them as one account. The
	// canonical form is "act_<digits>" — what design/connection.go's Pattern enforces on
	// a connection write and what ValidateAccountID demands of a request — but
	// trimAccountPrefix exists because a stored row and a persisted result blob "compare
	// equal regardless of which form each stored", so a row holding bare digits is a
	// shape this service reads elsewhere rather than a shape it refuses.
	//
	// Raw equality here refused exactly that row: stored "777" with the only request
	// form the validator accepts, "act_777", answered 400 for an account the connection
	// genuinely manages — and the message blamed the request, sending the operator to
	// fix a correct value. Found by Cursor Bugbot on PR #242 and reproduced before
	// fixing: of the three (stored, requested) pairs, only ("777", "act_777") was
	// wrongly refused, and ("act_777", "777") never reaches here at all because
	// ValidateAccountID rejects a bare-digit request first.
	//
	// matchesAccount's empty-created short-circuit cannot fire: requireMetaAccountID
	// above has already refused an empty stored id, and ValidateAccountID has refused an
	// empty request, so both operands are non-empty by this point.
	if !matchesAccount(stored, want) {
		// ErrAccountNotManagedByConnection, not ErrConnectionNotUsable: the stored
		// connection is usable, the REQUEST named a different account.
		return "", fmt.Errorf("%w: meta connection for project %s resolves to account %s, not the requested account %s",
			domain.ErrAccountNotManagedByConnection, projectID, stored, want)
	}
	// The REQUEST's form is returned, not the stored one, and that is load-bearing rather
	// than arbitrary. The two are now equivalent-but-not-identical (that is the point of
	// comparing through matchesAccount), and only the request's form is guaranteed
	// canonical: ValidateAccountID has already required `act_<digits>` of it, while a
	// stored row may hold bare digits. Returning `stored` for a legacy row therefore
	// traded one 400 for another — meta.Client refuses "777" with `must be act_<digits>`
	// — which is exactly what the prefix-equivalence test arm caught after the
	// matchesAccount fix alone.
	return want, nil
}

// Dispatch implements service.PlatformDispatcher for Meta.
func (d *MetaDispatcher) Dispatch(ctx context.Context, brief *model.CampaignBrief, platform model.Provider, config json.RawMessage) (camp *model.Campaign, err error) {
	// d.creds.resolve, not an existingResolver: Dispatch CREATES, so it is governed by the
	// forced-system flag rather than by an account a campaign was previously created under.
	res, creds, err := d.resolveMetaCredentials(ctx, brief.ProjectID, platform, d.creds.resolve)
	if err != nil {
		return nil, notCreated(err)
	}
	// Record WHICH ACCOUNT served this campaign on every exit that returns a row —
	// including the UNCONFIRMED/degraded paths that return a campaign alongside an error.
	// See stampProvenance for why this is a defer on the named return, not a per-return call.
	defer func() { res.stampProvenance(camp) }()
	accountID, err := requireMetaAccountID(res, brief.ProjectID)
	if err != nil {
		return nil, notCreated(err)
	}
	pageID := strings.TrimSpace(res.providerConfig["page_id"])
	if pageID == "" {
		// page_id is Required at connection creation (design/connection.go), so this is
		// unreachable through normal API validation; it only fires if a row somehow
		// stored an empty value. CreateCampaigns already returned 202 by the time Dispatch
		// runs, so this can't surface as a synchronous 4xx — notCreated marks it
		// NoUpstreamCreate so the orchestrator releases the pending claim instead of
		// retaining it for a create that may have partially landed, and the sentinel/reason
		// chain (ErrConnectionNotUsable/ErrProviderConfigInvalid) is what a human reads back
		// from the async job's failure log, same as every other stored-state defect here.
		return nil, notCreated(res.systemScoped(fmt.Errorf("%w: %w: meta connection for project %s is missing page id",
			domain.ErrConnectionNotUsable, domain.ErrProviderConfigInvalid, brief.ProjectID)))
	}

	var cfg metaConfig
	if err := unmarshalPlatformConfig(config, "metaConfig", &cfg); err != nil {
		return nil, notCreated(err)
	}
	// The bidding choice, validated before any upstream call; the one currency-dependent rule (a
	// whole number of minor units) is the client's, after its account preflight read and still
	// before anything is created.
	if err := checkBiddingShape(config, "metaConfig"); err != nil {
		return nil, notCreated(err)
	}
	plan, err := metaBidPlan(cfg)
	if err != nil {
		return nil, notCreated(err)
	}
	// The Instagram identity / EU DSA rules (meta.CheckPublishIdentity), validated before any Meta
	// request (the credential is already resolved by this point, as for the asset checks below).
	// PreflightCreate refused these synchronously already; this covers any path
	// that skipped it. The client runs the same check again as its own backstop.
	if err := checkMetaPublishIdentity(cfg); err != nil {
		return nil, notCreated(err)
	}
	// The partner gate and its rules (#1224), before any request.
	if err := checkMetaPartner(cfg); err != nil {
		return nil, notCreated(err)
	}
	// The call-to-action and conversion event gates and allow-lists (#550), before any request.
	if err := checkMetaCreativeOptions(cfg); err != nil {
		return nil, notCreated(err)
	}
	// The dynamic creative gate and its rules (#1154), before any Meta request.
	if err := checkMetaDynamicCreative(cfg, cfg.DynamicCreative); err != nil {
		return nil, notCreated(err)
	}
	// The video variant gate and shape (#550 gap 9), before any request.
	if err := checkMetaVideoVariants(cfg); err != nil {
		return nil, notCreated(err)
	}
	// The creative format and the carousel's cards (#550 gap 10), before any request.
	if err := checkMetaFormat(cfg); err != nil {
		return nil, notCreated(err)
	}
	// The placements gate and rules (#1145), before any Meta request.
	if err := checkMetaCreatePlacements(cfg); err != nil {
		return nil, notCreated(err)
	}
	// The Stories image gate and its rules (#1167), before any Meta request.
	if err := checkMetaStoryImages(cfg); err != nil {
		return nil, notCreated(err)
	}
	// The audience targeting gate and its shape (#550), before any Meta request. The client
	// normalizes it again and reads each custom audience before the first write.
	if err := checkMetaTargeting(cfg.Targeting, cfg.Placements, cfg.Objective); err != nil {
		return nil, notCreated(err)
	}
	// The awareness frequency cap gate and its rules (#550), before any Meta request.
	if err := checkMetaFrequencyCap(cfg.Objective, cfg.FrequencyCap); err != nil {
		return nil, notCreated(err)
	}
	// The conversions attribution window gate and its rules (#964), before any Meta request.
	if err := checkMetaAttributionSetting(cfg.Objective, cfg.AttributionSetting); err != nil {
		return nil, notCreated(err)
	}
	// The ad schedule gate and its rules (#550), before any Meta request.
	if err := checkMetaAdSchedule(cfg.LifetimeBudget, cfg.AdSchedule); err != nil {
		return nil, notCreated(err)
	}
	// The spend cap and brand-safety gates and rules (#835), before any Meta request.
	if err := checkMetaSpendCap(cfg.SpendCap); err != nil {
		return nil, notCreated(err)
	}
	if err := checkMetaBrandSafety(cfg.BrandSafety); err != nil {
		return nil, notCreated(err)
	}
	// The special ad category gate, its values and the targeting it allows (#1029), before any Meta
	// request.
	if err := checkMetaSpecialAdCategories(cfg.SpecialAdCategories, cfg.SpecialAdCategoryCountries, cfg.Targeting); err != nil {
		return nil, notCreated(err)
	}
	// The cost cap gate and its rules (#1038), before any Meta request.
	if err := checkMetaCostCap(cfg, cfg.CostCap, cfg.AdSchedule, plan.manual()); err != nil {
		return nil, notCreated(err)
	}
	// The campaign budget gate and its rules (#1205), before any Meta request.
	if err := checkMetaCampaignBudget(cfg, cfg.AdSchedule, cfg.FrequencyCap, cfg.SpendCap); err != nil {
		return nil, notCreated(err)
	}
	// The several ad sets gate, its rules and every check above on each entry (#1161), before any Meta
	// request.
	if cfg.AdSets, err = decodeMetaAdSets(config, cfg.CampaignBudget); err != nil {
		return nil, notCreated(err)
	}
	if err := checkMetaAdSets(cfg, metaAdSetChecks{
		dynamicCreative: cfg.DynamicCreative, categories: cfg.SpecialAdCategories, categoryCountries: cfg.SpecialAdCategoryCountries,
		costCap: cfg.CostCap, adSchedule: cfg.AdSchedule, manualBid: plan.manual(),
	}); err != nil {
		return nil, notCreated(err)
	}
	// The message ad gate and its rules (#1228), before any Meta request.
	if err := checkMetaMessageCreate(cfg); err != nil {
		return nil, notCreated(err)
	}
	// The phone call ad gate and its rules (#1226), before any Meta request.
	if err := checkMetaCallAd(cfg, cfg.Targeting, cfg.AdSets, plan.manual()); err != nil {
		return nil, notCreated(err)
	}
	// What the chosen optimization goal cannot be combined with (#1159), before any Meta request.
	if err := checkMetaGoalOptions(cfg, cfg.FrequencyCap, cfg.CostCap); err != nil {
		return nil, notCreated(err)
	}
	// The minimum ROAS gate and its rules (#1187), before any Meta request.
	if err := checkMetaMinROAS(cfg.OptimizationGoal, cfg.MinROAS); err != nil {
		return nil, notCreated(err)
	}
	// The Advantage+ creative opt-in gate (#831), before any Meta request.
	if err := checkMetaAdvantageCreative(cfg); err != nil {
		return nil, notCreated(err)
	}
	// The Advantage+ placements gate (#1037), before any Meta request.
	if err := checkMetaAdvantagePlacements(cfg); err != nil {
		return nil, notCreated(err)
	}
	// The Advantage+ campaign gate and its rules (#1233), before any Meta request.
	if err := checkMetaAdvantagePlus(cfg, cfg.Targeting, cfg.SpecialAdCategories); err != nil {
		return nil, notCreated(err)
	}
	// Recorded ONLY on a successful dispatch whose client confirms it created the entity that
	// carries the bid (result.BidApplied). A reused entity keeps its existing bidding, and a
	// partial may not have reached it, so both leave the strategy and bid NULL ("not recorded").
	var bidApplied bool
	defer func() {
		if err == nil && bidApplied {
			plan.stamp(camp)
		}
	}()
	bf, err := decodeBriefFields(brief)
	if err != nil {
		return nil, notCreated(err)
	}

	account := meta.AccountConfig{
		AccountID:      accountID,
		PageID:         pageID,
		Label:          res.label,
		CurrencyOffset: cfg.CurrencyOffset,
	}
	// hsToken is a documented TOP-LEVEL config envelope field (docs/api-catalog.md —
	// sibling to metaConfig, NOT nested in it), read via the shared envelope helper. A
	// request-supplied token takes precedence over the brief blobs; without this a
	// documented config.hsToken is silently ignored and the client falls back to the
	// event slug for utm_campaign, losing the HubSpot attribution.
	hsToken, err := envelopeHSToken(config)
	if err != nil {
		return nil, notCreated(err) // a wrong-typed hsToken is a caller error (pre-create)
	}
	if hsToken == "" {
		hsToken = bf.HSToken
	}

	// Resolve every variant's referenced image to BYTES before the client exists. Any
	// bad reference (malformed id, unknown/foreign asset, an asset with no bytes) fails
	// the dispatch HERE — notCreated marks it NoUpstreamCreate so the orchestrator
	// RELEASES the pending (brief, platform) claim instead of stranding it, and because
	// this runs before meta.NewClient below, no Meta call is made. The credential is
	// already resolved and decrypted by this point (resolveMetaCredentials runs first),
	// so this is a pre-spend boundary, not a pre-credential one.
	// A variant that carries an image URL instead resolves to nothing here and is
	// attached by the client as link_data.picture; the two are mutually exclusive per
	// variant and the client refuses a variant supplying both.
	// The release is deferred to the END OF THE DISPATCH, not to the resolve, because the
	// resolved bytes live in `variants` and the Meta client POSTs them to /adimages further
	// down this same function. Releasing earlier would hand the budget back while the memory
	// it accounts for is still resident, which is exactly the bound this reservation exists to
	// provide.
	//
	// THE DEFER GOES ABOVE THE ERROR CHECK, and that ordering is the fix for a real leak: it
	// used to sit below, so a failed resolve returned without ever running it. resolveVariantAssets
	// now unwinds its own reservations on error and hands back a no-op, so this defer is
	// harmless on the error path — but it is placed here so the two cannot disagree again.
	// releaseAssets is never nil, on any path.
	requested, what := cfg.Variants, "variant"
	if cfg.DynamicCreative != nil {
		requested, what = cfg.DynamicCreative.ImageVariants(), "dynamic creative image"
	}
	variants, releaseAssets, verr := d.resolveNamedAssets(ctx, brief, requested, what)
	defer releaseAssets()
	if verr != nil {
		return nil, notCreated(verr)
	}
	dynamicCreative := cfg.DynamicCreative
	if dynamicCreative != nil {
		dynamicCreative, variants = dynamicCreative.WithResolvedImages(variants), nil
	}

	stageToken, tacticToken := model.DispatchLabels(ctx).NameTokens()
	in := meta.CampaignInput{
		EventName: bf.EventName,
		EventSlug: brief.EventSlug,
		// Project stamped from the authenticated scope, not caller JSON (api-catalog).
		Project:         brief.ProjectID,
		RegistrationURL: bf.RegistrationURL,
		HSToken:         hsToken,
		Objective:       cfg.Objective,
		GeoTargets:      cfg.GeoTargets,
		Budget:          cfg.Budget,
		LifetimeBudget:  cfg.LifetimeBudget,
		StartDate:       cfg.StartDate,
		EndDate:         cfg.EndDate,
		Placements:      metaPlacements(cfg),
		PixelID:         cfg.PixelID,
		InstagramUserID: cfg.InstagramUserID,
		// The partner as the caller sent it; the client checks it again (#1224). Gated above.
		PartnerPageID:          cfg.PartnerPageID,
		PartnerInstagramUserID: cfg.PartnerInstagramUserID,
		DSABeneficiary:         cfg.DSABeneficiary,
		DSAPayor:               cfg.DSAPayor,
		// The RESOLVED variants (image bytes filled in), not cfg.Variants — cfg.Variants
		// stays pristine for campaignFromMeta's snapshot and degraded-count check.
		Variants: variants,
		BidCap:   plan.amount,
		// The button and the conversion event as the caller sent them; the client normalizes them
		// (#550). Gated above.
		CallToAction:    cfg.CallToAction,
		ConversionEvent: cfg.ConversionEvent,
		// The custom conversion as the caller sent it; the client checks it again (#1139). Gated above.
		CustomConversionID: cfg.CustomConversionID,
		// The traffic optimization goal as the caller sent it; the client normalizes it (#550). Gated above.
		OptimizationGoal: cfg.OptimizationGoal,
		// The awareness frequency cap; the client checks it again (#550). Gated above.
		FrequencyCap: cfg.FrequencyCap,
		// The conversions attribution window; the client checks it again (#964). Gated above.
		AttributionSetting: cfg.AttributionSetting,
		// The Instant Form as the caller sent it; the client checks it again and reads it (#550). Gated above.
		LeadFormID: cfg.LeadFormID,
		// The number the ads call; the client checks it again (#1226). Gated above.
		CallPhoneNumber: cfg.CallPhoneNumber,
		// The app the ads open a chat in; the client checks it again (#1228). Gated above.
		MessageApp: cfg.MessageApp,
		// The ad schedule; the client checks it again (#550). Gated above.
		AdSchedule: cfg.AdSchedule,
		// The campaign spend cap and the ad set's brand-safety block; the client checks both again
		// (#835). Gated above.
		SpendCap:    cfg.SpendCap,
		CostCap:     cfg.CostCap, // checked again by the client (#1038); gated above
		MinROAS:     cfg.MinROAS, // checked again by the client (#1187); gated above
		BrandSafety: cfg.BrandSafety,
		// The special ad category; the client checks it again (#1029). Gated above.
		SpecialAdCategories:        cfg.SpecialAdCategories,
		SpecialAdCategoryCountries: cfg.SpecialAdCategoryCountries,
		// The Advantage+ creative and multi-advertiser settings (#831): none while the flag is off.
		CreativeEnrollment: metaCreativeEnrollment(cfg),
		// The creative format as the caller sent it (#550 gap 10); gated above.
		Format: cfg.Format,
		// The existing post a boost promotes; the client checks and reads it (#1136). Gated above.
		BoostPost:           cfg.BoostPost,
		BoostInstagramMedia: cfg.BoostInstagramMedia,
		// The dynamic creative with its stored images resolved; the client checks it again (#1154). Gated above.
		DynamicCreative: dynamicCreative,
		// The audience targeting as the caller sent it; the client normalizes it (#550).
		Targeting: cfg.Targeting,
		// The several ad sets; the client checks them again (#1161). Gated above.
		AdSets: cfg.AdSets,
		// The budget on the campaign; the client checks it again (#1205). Gated above.
		CampaignBudget: cfg.CampaignBudget,
		// The Advantage+ request; the client checks it again and reads the state back (#1233). Gated above.
		AdvantagePlus: cfg.AdvantagePlus,

		// The name labels of the CLAIMED row (multi-campaign cs-3): its stored funnel stage and
		// tactic (model.DispatchLabels) and its slot version, never the request's. A retry of
		// that row composes the same name; an unlabelled slot-1 row composes its legacy name
		// byte for byte; slot 2 on gets a "#<n>" token, so it never shares slot 1's name.
		StageToken: stageToken,
		Tactic:     tacticToken,
		SlotToken:  model.SlotNameToken(model.DispatchSlotVersion(ctx)),
	}

	client := meta.NewClient(meta.Credentials{AccessToken: creds.AccessToken}, account, d.opts...)

	// Release the claim ONLY when result==nil. An ambiguous create (or a post-campaign
	// failure) returns a non-nil partial whose CampaignID may be empty but still means
	// "may exist" — gating on an empty CampaignID would wrongly release the claim.
	result, cerr := client.CreateCampaign(ctx, in)
	if cerr != nil {
		if result == nil {
			return nil, notCreated(fmt.Errorf("meta campaign creation failed before any upstream create: %w", cerr))
		}
		return campaignFromMeta(ctx, result, cfg), fmt.Errorf("meta campaign creation UNCONFIRMED: %w", cerr)
	}
	// Meta creates one ad per requested variant but treats per-variant ad failures as
	// NON-fatal (the client records them in Steps and continues), so a nil error can
	// still come back with AdCount < the number of variants requested — a DEGRADED
	// success. We do NOT return an error: the campaign IS created, so failing the job
	// would mislead and be unrecoverable by retry (idempotency short-circuits a
	// re-dispatch, never re-running the ad steps). Instead the shortfall is made VISIBLE
	// as a distinct created_degraded status (per-variant failures are in Result.Steps)
	// for a human/monitor to reconcile. Mirrors the reddit/twitter partial-ad handling.
	// All requested variants are valid here (the client fails fast on a malformed
	// variant), so metaRequestedAds(cfg) — one per variant, or one for a carousel
	// (#550 gap 10) — is the requested count.
	bidApplied = result.BidApplied
	camp = campaignFromMeta(ctx, result, cfg)
	if result.AdCount < metaRequestedAds(cfg) {
		camp.Status = campaignStatusCreatedDegraded
	}
	return camp, nil
}

// ToggleStatus pauses or resumes an existing Meta campaign on the platform. It resolves the
// connection (an inactive/undecryptable/incomplete connection is a clean 409, not a 503 —
// see resolveMetaCredentials), builds the client, and CASCADES the status to the campaign,
// its ad set, and every ad — Meta's create PAUSES all three, so toggling only the campaign
// to ACTIVE would not serve. campaign is the persisted row; the ad set id is read from its
// CampaignResult, and the ads are enumerated live via GET /{adSetID}/ads rather than from
// CampaignResult.Ads (which LFXV2-3295 does persist) — see UpdateCampaignAndChildrenStatus
// for why discovery is the deliberate choice. status is model.CampaignRunActive or
// model.CampaignRunPaused. Returns nil only when the platform confirms; an UNCONFIRMED
// outcome (including a partial cascade) is wrapped so the caller reports "verify before
// retry" (via the Unconfirmed() behavioral interface).
func (d *MetaDispatcher) ToggleStatus(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, status string) error {
	metaStatus, err := metaRunStatus(status)
	if err != nil {
		return err
	}
	res, creds, err := d.resolveMetaCredentials(ctx, projectID, platform, d.creds.existingResolver(metaCreationAccountID(campaign)))
	if err != nil {
		return err
	}
	// A status update targets the campaign node by id (POST /{campaignID}); it needs
	// neither page id nor account id (unlike Dispatch — see resolveMetaCredentials), so an
	// account cleared via PUT after the campaign was created does not block pausing or
	// resuming it.
	client := d.cachedMetaClient(projectID, platform, res, creds)
	// Cascade to the ad set (and its ads) as well as the campaign: CreateCampaign PAUSES the
	// campaign, ad set, and every ad, so toggling only the campaign to ACTIVE would not serve.
	// The ad set id is read from the persisted CampaignResult. The ads are DISCOVERED via
	// GET /{adSetID}/ads even though CampaignResult.Ads now records the ones this service
	// created: a live enumeration also covers ads added to the ad set since dispatch, and
	// works for rows written before that field existed.
	// Provenance BEFORE the provisioning guard below, deliberately. A campaign id is unique
	// only within an ad account, so a connection re-pointed since create would address an
	// unrelated campaign — and this path CHANGES delivery, so a collision pauses or activates
	// something this project does not own. "This row has no ad set" is only a meaningful
	// answer once the row is known to belong to the resolved account: on a re-pointed
	// connection the persisted ad set id describes a campaign in a DIFFERENT account, so
	// answering 409-not-provisioned there would explain the wrong campaign. Ordering the two
	// the other way makes a foreign-account ACTIVATE report a missing ad set instead of the
	// mismatch — the trap microsoft.go records at the same seam.
	if err := verifyMetaAccountMatch("toggle meta campaign status", campaign, res.accountID); err != nil {
		return err
	}
	if model.MetaHasSeveralAdSets(campaign.Result) {
		return d.toggleSeveralAdSets(ctx, client, res, campaign, metaStatus)
	}
	adSetID := metaAdSetID(campaign)
	// ACTIVATE requires a servable tree. A legacy/incomplete "created" row can lack the ad
	// set id (absent/unparseable Result), so activating would fail without ever serving.
	// Refuse before any HTTP call and return ErrCampaignNotProvisioned so the service maps it
	// to a 409 state error (the platform is never contacted), not the default 503 — matching
	// the reddit path. Pausing needs no child id (pausing the parent stops delivery).
	if metaStatus == meta.StatusActive && strings.TrimSpace(adSetID) == "" {
		return fmt.Errorf("%w: meta campaign %s cannot be activated because this service has no record of its ad set — either it was never provisioned, or the campaign was ADOPTED, which records no serving resources and leaves un-pausing to Meta Ads Manager", domain.ErrCampaignNotProvisioned, campaign.PlatformCampaignID)
	}
	// A DELIBERATE pause of the recorded ad set, made through toggle-meta-ad-set-status and still
	// on record in the row (LFXV2-2665, product decision 2026-10-13), survives a campaign
	// pause/resume: ACTIVATE then flips the ads and the campaign but leaves the ad set PAUSED.
	// Only resuming the ad set through that lever clears the record. A PAUSE cascades as always.
	// Deliberate per-ad pauses made through toggle-meta-ad-status (#550, gap 14) survive a campaign
	// resume the same way: ACTIVATE leaves each held ad PAUSED, after reading Meta to prove it is.
	var uerr error
	holdAdSet := metaStatus == meta.StatusActive && model.MetaAdSetHeldPaused(campaign.Result, adSetID)
	var heldAds []string
	if metaStatus == meta.StatusActive {
		heldAds = model.MetaUserPausedAdIDs(campaign.Result)
	}
	if holdAdSet || len(heldAds) > 0 {
		// The record is the row's, not Meta's: an UNCONFIRMED pause that never applied, or an ad
		// set or ad re-activated in Ads Manager, leaves it over an ACTIVE object, and holding
		// activation would then switch on the rest over a serving one. So Meta is READ first,
		// before anything is written (fail closed).
		heldAccount := metaHeldAccount(res, campaign)
		if holdAdSet {
			if _, herr := verifyMetaHeldAdSetPaused(ctx, client, campaign, adSetID, heldAccount); herr != nil {
				return herr
			}
			slog.InfoContext(ctx, "meta campaign activate leaves its deliberately paused ad set paused",
				"platform_campaign_id", campaign.PlatformCampaignID, "ad_set_id", adSetID)
		}
		if herr := verifyMetaHeldAdsPaused(ctx, client, campaign, []string{adSetID}, heldAccount, heldAds); herr != nil {
			return herr
		}
		if len(heldAds) > 0 {
			slog.InfoContext(ctx, "meta campaign activate leaves its deliberately paused ads paused",
				"platform_campaign_id", campaign.PlatformCampaignID, "ad_set_id", adSetID, "held_ads", len(heldAds))
		}
		uerr = client.ActivateCampaignHolding(ctx, campaign.PlatformCampaignID, adSetID, holdAdSet, heldAds)
	} else {
		uerr = client.UpdateCampaignAndChildrenStatus(ctx, campaign.PlatformCampaignID, adSetID, metaStatus)
	}
	return metaToggleError(uerr)
}

// metaHeldAccount is the account the held objects must be reported under: the connection's selection,
// or — when that selection was cleared after the pause — the account the campaign was CREATED under,
// exactly as the toggle itself supports a cleared selection (verifyMetaAccountMatch already proved the
// two agree whenever both are present).
func metaHeldAccount(res *resolved, campaign *model.Campaign) string {
	if id := strings.TrimSpace(res.accountID); id != "" {
		return id
	}
	return metaCreationAccountID(campaign)
}

// metaToggleError classifies a cascade's error. An activate refused up front because an ad set has zero
// ads is a local/state error (the platform mutation never ran), so it is ErrCampaignNotProvisioned →
// 409, not the default 503 — deterministic "reprovision", not a transient "verify/retry". Mirrors the
// LinkedIn dispatcher's zero-creatives handling.
func metaToggleError(err error) error {
	switch {
	case err == nil:
		return nil
	case meta.IsNotServable(err):
		return fmt.Errorf("%w: %s", domain.ErrCampaignNotProvisioned, err.Error())
	case meta.IsOutcomeUnconfirmed(err):
		return &unconfirmedToggleError{err: err}
	}
	return err
}

// verifyMetaHeldAdSetPaused reads the held ad set (GET /{id}?fields=id,campaign_id,account_id,
// status) before a holding ACTIVATE. Its CONFIGURED status decides — the effective status of an
// ad set under a paused campaign is CAMPAIGN_PAUSED whatever it is configured to, and it is the
// configured status that serves once the campaign is ACTIVE:
//
//   - PAUSED, or DELETED/ARCHIVED (which cannot serve) → nil: the activation may hold it. gone reports the
//     latter two.
//   - ACTIVE → domain.ErrMetaHeldAdSetActive (409), nothing written. Refusing rather than
//     pausing it here keeps the campaign toggle's contract — it never writes an ad set's status
//     the operator did not ask for in this call — and the remedy is explicit: pause the ad set,
//     or clear the record by resuming it, through toggle-meta-ad-set-status.
//   - The read fails, reports another campaign or account, or an unrecognised status → an
//     ordinary error (the campaign toggle's 503 "the campaign was not modified"): a pure read
//     preceded it, so nothing was written, and nothing is activated.
func verifyMetaHeldAdSetPaused(ctx context.Context, client *meta.Client, campaign *model.Campaign, adSetID, accountID string) (gone bool, err error) {
	const op = "verify the held meta ad set before activating its campaign"
	if normalizeMetaAccountID(accountID) == "" {
		// Neither the connection nor the row names the account, so the ad set's identity cannot
		// be proven: fail closed (nothing written, nothing activated).
		return false, fmt.Errorf("%s: neither the connection nor the campaign records an ad account to check ad set %s against; nothing was changed", op, adSetID)
	}
	state, err := client.GetAdSetState(ctx, adSetID)
	if err != nil {
		return false, fmt.Errorf("%s: %v (nothing was changed)", op, err)
	}
	if state.CampaignID != campaign.PlatformCampaignID || normalizeMetaAccountID(state.AccountID) != normalizeMetaAccountID(accountID) {
		return false, fmt.Errorf("%s: ad set %s is reported under campaign %s / account %s, not %s / %s; nothing was changed",
			op, adSetID, state.CampaignID, state.AccountID, campaign.PlatformCampaignID, accountID)
	}
	switch state.Status {
	case meta.StatusPaused:
		return false, nil
	case meta.StatusDeleted, meta.StatusArchived:
		return true, nil
	case meta.StatusActive:
		return false, fmt.Errorf("%s: ad set %s is ACTIVE on Meta although this service holds it as deliberately paused: %w",
			op, adSetID, domain.ErrMetaHeldAdSetActive)
	default:
		return false, fmt.Errorf("%s: ad set %s reports a status this service does not recognise (%d bytes); nothing was changed", op, adSetID, len(state.Status))
	}
}

// metaMetricsWindow maps the platform-agnostic model.MetricsWindow vocabulary to Meta's
// own MetricsWindow literals (Insights date_preset values). All seven shared windows are
// supported, so this is a pure rename, not a subset like X Ads' 7-day-capped mapping.
func metaMetricsWindow(w model.MetricsWindow) (meta.MetricsWindow, error) {
	switch w {
	case model.MetricsWindowToday:
		return meta.WindowToday, nil
	case model.MetricsWindowYesterday:
		return meta.WindowYesterday, nil
	case model.MetricsWindowLast7Days:
		return meta.WindowLast7Days, nil
	case model.MetricsWindowLast14Days:
		return meta.WindowLast14Days, nil
	case model.MetricsWindowLast30Days:
		return meta.WindowLast30Days, nil
	case model.MetricsWindowThisMonth:
		return meta.WindowThisMonth, nil
	case model.MetricsWindowLastMonth:
		return meta.WindowLastMonth, nil
	default:
		return "", fmt.Errorf("unsupported metrics window %q", w)
	}
}

// cachedMetaClient returns the client for this connection, building it only when there is no live
// entry for the row identity the credential just resolved from.
//
// Shared by the TOGGLE and METRICS paths, which build an IDENTICAL client: both target the
// campaign node by id and need neither page id nor account id, so the account config reduces to
// the connection's own account and label. Dispatch is deliberately NOT a caller — it builds from
// a fuller AccountConfig (page id, and the account required for a create), so caching it under
// this key would let a toggle and a create serve each other's client. That is the same split
// Microsoft draws between dispatch and discovery.
//
// Entry validation is the credential's own (row id + version), so a rotation invalidates the
// client in the same step that invalidates the credential; a stale client is a stale credential.
// It takes the already-resolved creds and *resolved rather than re-deriving them, so the
// status/decode/completeness rules still run on the FRESH row on every call: only construction is
// cached.
func (d *MetaDispatcher) cachedMetaClient(projectID string, platform model.Provider, res *resolved, creds metaCreds) *meta.Client {
	key, connID, version := res.cacheIdentity(projectID, platform)
	build := func() *meta.Client {
		return meta.NewClient(
			meta.Credentials{AccessToken: creds.AccessToken},
			meta.AccountConfig{AccountID: strings.TrimSpace(res.accountID), Label: res.label},
			d.opts...,
		)
	}
	built, err := d.clients.buildOnce(key, connID, version, func() (any, error) {
		return build(), nil
	})
	if err != nil {
		// Unreachable: the closure above never returns an error. Build directly rather than
		// propagating, so this helper keeps its total signature.
		return build()
	}
	client, isClient := built.(*meta.Client)
	if !isClient {
		// Unreachable: this cache is written only by the closure above. Rebuild rather than
		// assert, so a future second writer cannot turn a type confusion into a panic.
		return build()
	}
	return client
}

// ReadMetrics implements service.MetricsReader for Meta. It resolves the same connection
// ToggleStatus does (no page id or account id required — a metrics read targets the
// campaign node by id via GET /{campaignID}/insights, like the status update; see
// resolveMetaCredentials) and reads the campaign's live Insights metrics, mapping the
// platform-agnostic window to Meta's own vocabulary via metaMetricsWindow before calling
// the client.
func (d *MetaDispatcher) ReadMetrics(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, window model.MetricsWindow) (*model.CampaignMetrics, error) {
	res, creds, err := d.resolveMetaCredentials(ctx, projectID, platform, d.creds.existingResolver(metaCreationAccountID(campaign)))
	if err != nil {
		return nil, err
	}
	metaWindow, err := metaMetricsWindow(window)
	if err != nil {
		return nil, err
	}
	client := d.cachedMetaClient(projectID, platform, res, creds)
	// Prove the persisted campaign belongs to the account this read is scoped to.
	// resolveMetaCredentials returns the project's CURRENT connection, which can have been
	// re-pointed since create; GET /{campaignID}/insights under a different account yields
	// either a false "no data" or ANOTHER campaign's numbers presented as this campaign's
	// measurement — the failure-as-measurement class this path refuses throughout.
	if err := verifyMetaAccountMatch("read meta campaign metrics", campaign, res.accountID); err != nil {
		return nil, err
	}
	// Conversions (#550 gap 6). The Insights edge has no scalar conversions field: they arrive
	// in the `actions` list as {action_type, value}, and which action type counts is a per-campaign
	// choice. That choice IS recorded for a campaign this service created with the conversions
	// objective or as a website leads campaign (CampaignResult.ConversionEvent, #559, or
	// CustomConversionID, #1139), so only such a campaign, and only while
	// META_CONVERSIONS_METRICS_ENABLED is "true", has its conversions counted; every other campaign
	// reports them as unavailable, even when the extended read (#987) requests actions. Never a guessed action type: a wrong one
	// would count another action, or leave conversions unavailable and hide real ones.
	actionType := metaConversionActionType(campaign)
	extended := os.Getenv(constants.EnvMetaExtendedMetricsEnabled) == "true"
	m, err := client.ReadCampaignMetrics(ctx, campaign.PlatformCampaignID, metaWindow, meta.MetricsOptions{ConversionActionType: actionType, Extended: extended})
	if err != nil {
		return nil, err
	}
	out := &model.CampaignMetrics{
		CampaignID:        m.CampaignID,
		Window:            window,
		Impressions:       m.Impressions,
		Clicks:            m.Clicks,
		CostMicros:        m.CostMicros,
		Ctr:               m.Ctr,
		ConversionsStatus: model.ConversionsUnavailable,
		// #987, #1201, #1204; not set unless META_EXTENDED_METRICS_ENABLED is "true".
		Reach:            m.Reach,
		Frequency:        m.Frequency,
		LandingPageViews: m.LandingPageViews,
		ThruPlays:        m.ThruPlays,

		Results:             m.Results,
		ResultIndicator:     m.ResultIndicator,
		CostPerResultMicros: m.CostPerResultMicros,
	}
	switch {
	case actionType == "":
	case m.Conversions != nil:
		// ResolvedConversionsStatus turns a zero against zero clicks into no_conversions, as for
		// every other channel.
		out.Conversions, out.ConversionsStatus = m.Conversions, model.ConversionsReported
	case m.Clicks == 0:
		out.ConversionsStatus = model.ConversionsNoConversions
		// Otherwise Meta listed no such action against real clicks. That is no data, not a zero, so it
		// stays unavailable and the no_conversions rule does not fire on it (lfx-self-serve#1624).
	}
	// Leads only where the ads carry an instant form: on any other campaign a 0 would read as a
	// form nobody filled in.
	if metaUsesLeadForm(campaign) {
		out.Leads = m.OnFacebookLeads
	}
	return out, nil
}

// metaUsesLeadForm reports whether the row's create result records the instant form its ads carry
// (meta.CampaignResult.LeadFormID). The config snapshot is not used: a caller can replace it, which
// would hide real leads or publish a false zero. A row created before #987 records no form.
func metaUsesLeadForm(campaign *model.Campaign) bool {
	if campaign == nil || len(campaign.Result) == 0 {
		return false
	}
	var blob meta.CampaignResult
	return json.Unmarshal(campaign.Result, &blob) == nil && blob.LeadFormID != ""
}

// metaConversionActionType returns the Insights action_type whose count is this campaign's
// conversions: the one for the custom conversion (#1139) or the conversion event its create result
// records (meta.CampaignResult.CustomConversionID, ConversionEvent, set only when this service created
// the ad set with the conversions objective or as a website leads campaign), and only while META_CONVERSIONS_METRICS_ENABLED is "true". "" means
// conversions are not read.
func metaConversionActionType(campaign *model.Campaign) string {
	if os.Getenv(constants.EnvMetaConversionsMetricsEnabled) != "true" || campaign == nil || len(campaign.Result) == 0 {
		return ""
	}
	var blob meta.CampaignResult
	if err := json.Unmarshal(campaign.Result, &blob); err != nil {
		return ""
	}
	t, ok := meta.ConversionActionType(blob.ConversionEvent)
	if blob.CustomConversionID != "" {
		t, ok = meta.CustomConversionActionType(blob.CustomConversionID)
	}
	if !ok {
		return ""
	}
	return t
}

// metaAdSetID pulls the ad set id the create path stored in the persisted CampaignResult
// blob. A missing/unparseable blob yields "" (the campaign is toggled alone — the service
// already blocks toggling a degraded campaign, and on Meta the CAMPAIGN status is the
// effective delivery gate, so a PAUSE without the ad set id still stops serving; only an
// ACTIVATE requires it, and ToggleStatus refuses that up front — see the guard above).
//
// It unmarshals into the SAME meta.CampaignResult type the create path marshals into Result
// (campaignFromMeta), rather than a private struct with a hardcoded "AdSetID" key. This keeps
// ONE definition of the persisted wire shape: if the CampaignResult field/tag is ever renamed,
// reader and writer move together instead of silently desyncing (the previous inline struct
// matched only by coincidence of Go's default field-name marshaling). Making the dependency on
// the create-path result explicit was the intent behind the review note; a dedicated
// model.Campaign.PlatformAdSetID column was considered but is Meta-specific (no other platform
// has an ad set) and would need a schema migration on the shared campaigns table — this keeps
// the fix proportional to a status-toggle PR while removing the fragility.
func metaAdSetID(campaign *model.Campaign) string {
	if campaign == nil || len(campaign.Result) == 0 {
		return ""
	}
	var blob meta.CampaignResult
	if err := json.Unmarshal(campaign.Result, &blob); err != nil {
		return ""
	}
	return blob.AdSetID
}

// metaCreationAccountID reports the ad account the campaign was CREATED under, normalised to
// Meta's documented "act_<digits>" form, or "" when the persisted result blob does not record
// it.
//
// Prefers the explicit AccountID the create path now stamps, and falls back to the act= query
// parameter of the MetaURL the blob has always carried — the create path builds that as
// ".../adsmanager/manage/campaigns?act=" + the account id with its "act_" prefix STRIPPED, so
// the fallback re-adds the prefix to yield the same vocabulary the connection uses. Rows
// written BEFORE the explicit field existed therefore stay checkable rather than silently
// unguarded. Mirrors microsoftCreationAccountID and googleAdsCreationCustomerID.
//
// It unmarshals into the SAME meta.CampaignResult type the create path marshals into Result
// (campaignFromMeta), for the reason metaAdSetID records: one definition of the persisted wire
// shape, so reader and writer move together rather than desyncing.
//
// An EMPTY return means "unknown, proceed": absence must not become a new failure signal for
// pre-existing rows, so only a present-AND-different id is treated as a mismatch by callers.
func metaCreationAccountID(campaign *model.Campaign) string {
	if campaign == nil || len(campaign.Result) == 0 {
		return ""
	}
	var blob meta.CampaignResult
	if err := json.Unmarshal(campaign.Result, &blob); err != nil {
		return ""
	}
	if id := normalizeMetaAccountID(blob.AccountID); id != "" {
		return id
	}
	u, err := url.Parse(blob.MetaURL)
	if err != nil {
		return ""
	}
	return normalizeMetaAccountID(u.Query().Get("act"))
}

// normalizeMetaAccountID puts a Meta ad account id into the single "act_<digits>" vocabulary
// both sides of the provenance comparison must speak. The connection stores the prefixed form
// while MetaURL carries the bare digits, so comparing them raw would report every legacy row
// as a mismatch — a false 409 on a campaign that is perfectly in scope.
//
// Anything that is not a well-formed id normalises to "" — "unknown" — rather than to some
// non-empty token. That is what keeps a malformed value in the guard's "proceed" arm instead
// of letting it act as a REAL account: a bare "act_" (or a stray "act_abc") carries no account,
// but returning it non-empty would compare unequal to every legitimate connection and
// manufacture a false mismatch on a campaign nobody can re-point. Rejecting to "" costs
// nothing, because such a value could never have named an account in the first place.
//
// Meta's documented form is "act_<digits>" (design/connection.go constrains the stored
// connection id to ^act_[0-9]+$), so digits are the whole of the accepted shape and the
// prefix is stripped at most once — "act_act_777" names no account either.
func normalizeMetaAccountID(id string) string {
	digits := strings.TrimPrefix(strings.TrimSpace(id), "act_")
	if digits == "" {
		return ""
	}
	for _, r := range digits {
		if r < '0' || r > '9' {
			return ""
		}
	}
	return "act_" + digits
}

// verifyMetaAccountMatch refuses an operation on a campaign that was created under a DIFFERENT
// ad account than the project's current connection resolves to.
//
// Meta campaign ids are unique only WITHIN an ad account, and a project's connection can be
// re-pointed between create and a later read/toggle. Without this check the stored
// PlatformCampaignID is addressed against the NEW account, where it either matches nothing —
// rendered on the read path as a campaign with genuinely zero activity — or collides with an
// unrelated campaign, whose numbers become this campaign's measurement or whose delivery is
// changed by the toggle.
//
// Shared by ReadMetrics and ToggleStatus so the two cannot drift, and returns
// domain.ErrCampaignAccountMismatch exactly as the google-ads and microsoft adapters do.
//
// BOTH sides may be unknown, and neither unknown is a mismatch. An absent CREATED id is the
// pre-existing-row case every adapter documents. An empty CURRENT id is specific to Meta:
// unlike every sibling, toggle and metrics deliberately do NOT require an account selection —
// they address the campaign node by id (POST /{campaignID}, GET /{campaignID}/insights) and
// never read AccountConfig.AccountID, so a connection whose account was cleared via PUT can
// still pause a campaign and read its metrics (see resolveMetaCredentials, and the
// NoAccountIDNeeded tests that pin it). "Not selected" is an ABSENCE, not a different account:
// treating it as one would 409 exactly those paths for any row that records provenance — which,
// via the MetaURL act= fallback, is nearly every historical row — turning a working pause into
// a failure. It would also render the message as "resolves to account " with an empty name.
//
// Takes the account id as a plain string rather than the client the microsoft/reddit/twitter
// siblings accept: those build their client inside a resolve* helper and the caller never holds
// the raw id, so client.AccountID() is their only accessible source. Here — and on linkedin —
// the call site already has res.accountID in hand. normalizeMetaAccountID is applied inside, so
// callers pass the connection value untouched and one place owns the vocabulary.
func verifyMetaAccountMatch(op string, campaign *model.Campaign, accountID string) error {
	created := metaCreationAccountID(campaign)
	current := normalizeMetaAccountID(accountID)
	if created == "" || current == "" || created == current {
		return nil
	}
	return fmt.Errorf("%s: campaign %s was created under meta ad account %s but the project's current connection resolves to account %s: %w",
		op, campaign.PlatformCampaignID, created, current, domain.ErrCampaignAccountMismatch)
}

// metaRunStatus maps the service run state (active/paused) to Meta's status enum.
func metaRunStatus(status string) (string, error) {
	switch status {
	case model.CampaignRunActive:
		return meta.StatusActive, nil
	case model.CampaignRunPaused:
		return meta.StatusPaused, nil
	default:
		return "", fmt.Errorf("unsupported campaign run status %q (want %q or %q)", status, model.CampaignRunActive, model.CampaignRunPaused)
	}
}

// metaSnapshotConfig returns the copy of cfg that is persisted to config_snapshot (stored
// UNENCRYPTED and indexed).
//
// Every variant's ImageURL goes through sanitizeSnapshotURL: a creative image URL is
// caller-supplied and may be PRE-SIGNED, whose signature is a bearer credential granting
// time-boxed read access. This is the SUCCESS path — it runs on every create with an image,
// not only on failures — so scrubbing the error sinks alone never covered it. Same reason and
// same helper as redditSnapshotConfig's PostURL.
//
// DynamicCreative's image URLs and texts get the same two treatments (metaSnapshotDynamicCreative, #1154).
//
// Every other caller string the client does not shape-check goes through
// sanitizeSnapshotText — the helper X's tweetText and Microsoft's keywords use — which
// reduces any link-shaped run to scheme+host and drops one carrying userinfo. The fields that
// matter are Variants[].PrimaryText, Headline and Description: operator-authored ad copy where
// a link gets pasted, and a password-reset URL keeps its secret in the PATH as readily as in
// the query. DSABeneficiary/DSAPayor (caller-typed names), PixelID (shape-checked only when
// the objective promotes a pixel, so an unused one reaches the snapshot as typed) and
// GeoTargets (validateGeoTargets FILTERS an invalid entry out of what is sent, so the snapshot
// would otherwise keep it as typed) get the same treatment; an ordinary name, id or country
// code passes through unchanged.
//
// Kept verbatim: Objective (refused by the client unless it names a known objective),
// CallToAction, ConversionEvent, OptimizationGoal and Format (#550: refused unless allow-listed, so
// only their casing can differ from what was sent), BoostPost and BoostInstagramMedia (#1136, #1202: refused unless a numeric post id),
// InstagramUserID, PartnerPageID, PartnerInstagramUserID and CustomConversionID (refused unless numeric), Variants[].ImageAssetID,
// StoryImageAssetID and VideoAssetID (stored asset keys; the snapshot guard reads them),
// numbers, flags and dates. ImageBytes, StoryImageBytes, VideoBytes and their MIME types are json:"-" and
// never reach the snapshot.
// Bidding is kept verbatim too: resolveBidding refuses a strategy other than automatic or
// manual before anything is sent, and bidAmount is a number
// (TestConfigSnapshot_BiddingRoundTripsThroughTheValidator replays the stored copy).
//
// cfg is passed by value but its slices share backing arrays with the config Dispatch sends,
// so every slice that is rewritten is REALLOCATED first: the FULL url and text must still
// reach Meta, and only the stored copy is redacted.
func metaSnapshotConfig(cfg metaConfig) metaConfig {
	snapshot := cfg
	snapshot.GeoTargets = sanitizeSnapshotTexts(cfg.GeoTargets)
	snapshot.SpecialAdCategories = sanitizeSnapshotTexts(cfg.SpecialAdCategories)
	snapshot.SpecialAdCategoryCountries = sanitizeSnapshotTexts(cfg.SpecialAdCategoryCountries)
	snapshot.PixelID = sanitizeSnapshotText(cfg.PixelID)
	snapshot.DSABeneficiary = sanitizeSnapshotText(cfg.DSABeneficiary)
	snapshot.DSAPayor = sanitizeSnapshotText(cfg.DSAPayor)
	if cfg.Variants != nil {
		snapshot.Variants = make([]meta.AdVariant, len(cfg.Variants))
		copy(snapshot.Variants, cfg.Variants)
		for i := range snapshot.Variants {
			v := &snapshot.Variants[i]
			v.ImageURL = sanitizeSnapshotURL(cfg.Variants[i].ImageURL)
			v.LinkURL = sanitizeSnapshotURL(cfg.Variants[i].LinkURL)
			v.StoryImageURL = sanitizeSnapshotURL(cfg.Variants[i].StoryImageURL)
			v.PrimaryText = sanitizeSnapshotText(cfg.Variants[i].PrimaryText)
			v.Headline = sanitizeSnapshotText(cfg.Variants[i].Headline)
			v.Description = sanitizeSnapshotText(cfg.Variants[i].Description)
		}
	}
	snapshot.AdSets = metaSnapshotAdSets(cfg.AdSets)
	snapshot.DynamicCreative = metaSnapshotDynamicCreative(cfg.DynamicCreative)
	return snapshot
}

// campaignFromMeta maps the client result to the persistence model.
func campaignFromMeta(ctx context.Context, r *meta.CampaignResult, cfg metaConfig) *model.Campaign {
	c := &model.Campaign{
		PlatformCampaignID: r.CampaignID,
		CampaignName:       r.CampaignName,
		Status:             campaignStatusCreated,
	}
	// Persist the budget/schedule/config the caller supplied (Meta honors a
	// lifetime-vs-daily budget flag). ConfigSnapshot captures the validated config with its
	// caller URLs and free text redacted — see metaSnapshotConfig.
	applyCampaignConfig(ctx, c, metaRowBudget(cfg), cfg.LifetimeBudget, cfg.StartDate, cfg.EndDate, metaSnapshotConfig(cfg))
	if raw, err := json.Marshal(r); err != nil {
		// A marshal failure should be near-impossible for this plain struct, but do NOT
		// swallow it: on the degraded/ambiguous-orphan paths Result is the sole carrier
		// of the per-variant failure Steps and the reconcile-by-name payload, so a
		// silently-empty Result loses reconciliation data precisely when it's most
		// needed. Log it (the row is still persisted with its id/status). Mirrors the
		// linkedin adapter.
		slog.WarnContext(ctx, "failed to marshal meta campaign result blob (Result left empty)",
			"campaign_id", c.PlatformCampaignID, "error", err)
	} else {
		c.Result = raw
	}
	return c
}

// resolveMetaDiscoveryClient builds a Meta client for the ACCOUNT-DISCOVERY path.
//
// The stored-state checks are resolveMetaCredentials' — active status, decodable blob,
// non-empty access token, each tagged with domain.ErrConnectionNotUsable plus its reason
// sentinel and passed through systemScoped. This function deliberately does not repeat
// them. It did once, and that duplication was the defect: the two copies classified the
// same three conditions, so a later change to either — a fourth check, a different sentinel,
// a message that stops dropping the decode cause — would have silently applied to only one
// of "can this connection dispatch?" and "can this connection be asked what it reaches?".
// One source, one error contract, and the discovery endpoint's 400-vs-503 mapping stays
// pinned to the same sentinels the dispatch path answers with.
//
// What IS specific to discovery is what is not required: no account id. That omission is the
// point of the endpoint — it exists to answer "which ad account should this connection
// use?", so demanding one would make it reachable only by connections that no longer need
// it. resolveMetaCredentials never consults the account id (see its godoc for why the
// metrics and toggle paths do not either); Dispatch adds that requirement separately with
// requireMetaAccountID, and this path simply does not call it. That is exactly what makes
// credentials-only bootstrap work: a connection created with an access token and a page id
// but no account_id is usable HERE, which is how its owner discovers the id to PUT.
//
// AccountConfig is left ZERO for the same reason. GET /me/adaccounts is account-agnostic:
// it asks what the TOKEN reaches, so scoping the client to one of the answers would narrow
// the response to a subset of the question.
func (d *MetaDispatcher) resolveMetaDiscoveryClient(ctx context.Context, projectID string, platform model.Provider) (*meta.Client, error) {
	_, creds, err := d.resolveMetaCredentials(ctx, projectID, platform, d.creds.resolve)
	if err != nil {
		return nil, err
	}
	return meta.NewClient(meta.Credentials{AccessToken: creds.AccessToken}, meta.AccountConfig{}, d.opts...), nil
}

// resolveMetaMonitorClient builds the account-agnostic client for the account-monitor read of
// accountID (#615), returning the resolved row as well so requireMetaManagedAccount can check the
// requested account against it.
//
// It resolves through credsSource.monitorResolver, the rule Google's monitor adopted in #591
// (googleads.go's resolveGoogleAdsMonitorClient): the project's own connection when it is
// configured for accountID; otherwise the LF system row when THAT is configured for it; otherwise
// the project's own connection again, whose guard then answers as before. So a project whose
// campaigns were created on the LF system account — every project with no Meta connection of its
// own, every project that disconnected its own, and every project while forced-system creation
// is on — can monitor them.
//
// The round-16 review refused the system fallback here outright, because the read then returned
// every campaign on the account, and the shared LF credential would have shown one foundation
// another's spend. Orchestrator.ReadAccountCampaignMetrics now reduces the read to the campaigns
// this service recorded for the project before anything leaves the service (scopeAccountMonitor,
// filterMonitorRows), and MonitorScopeForAccount refuses one recorded under another account with
// a 409. The rule kept from the refusal: the LF system credential reads only the account the LF
// system row is configured for; any other account is a 404 (noOwnConnection) with no upstream
// call, unless the system row's stored account id is malformed, which is the system-row defect
// (#709, credsSource.monitorResolver).
func (d *MetaDispatcher) resolveMetaMonitorClient(ctx context.Context, projectID string, platform model.Provider, accountID string) (*meta.Client, *resolved, error) {
	res, creds, err := d.resolveMetaCredentials(ctx, projectID, platform, d.creds.monitorResolver(accountID))
	if err != nil {
		return nil, res, err
	}
	return meta.NewClient(meta.Credentials{AccessToken: creds.AccessToken}, meta.AccountConfig{}, d.opts...), res, nil
}

// resolveOwnedMetaDiscovery is resolveMetaDiscoveryClient WITHOUT the LF system fallback, for
// the connection test.
//
// It calls resolveMetaCredentials bound to d.creds.resolveOwned instead of d.creds.resolve, so
// a project with no Meta connection of its own gets domain.ErrNotFound (via noOwnConnection)
// instead of a credential borrowed from the shared LF system row.
//
// It returns the resolved row as well as
// the client. ProbeConnection needs both — the client to make the call, and the row to know
// WHICH ad account the connection is configured for, which is the half of a connection test
// that "does the token authenticate" does not answer.
func (d *MetaDispatcher) resolveOwnedMetaDiscovery(ctx context.Context, projectID string, platform model.Provider) (*meta.Client, *resolved, error) {
	res, creds, err := d.resolveMetaCredentials(ctx, projectID, platform, d.creds.resolveOwned)
	if err != nil {
		return nil, res, err
	}
	return meta.NewClient(meta.Credentials{AccessToken: creds.AccessToken}, meta.AccountConfig{}, d.opts...), res, nil
}

// ProbeConnection verifies the project's stored Meta connection against Meta itself: it reads
// the ad accounts the stored access token reaches, then checks the configured account is among
// them.
//
// It satisfies the service-side ConnectionProber interface, type-asserted by
// Orchestrator.ProbeConnection for the connection-test endpoint. Read-only: it creates,
// changes and deletes nothing.
//
// resolveOwnedMetaDiscovery (d.creds.resolveOwned), never d.creds.resolve — see
// GoogleAdsDispatcher.ProbeConnection for the shared rationale: the forced-system fallback
// would have a project with no Meta connection of its own silently verify the shared LF system
// row and report a connection it does not have as healthy.
//
// The STORED id is held to meta.ValidateAccountID — the act_<digits> rule — before Meta is
// contacted, and a row that fails it is refused as accountIDNotUsable. It used to be enough
// that the id compared equal to an enumerated one with the act_ prefix stripped off both
// sides, which quietly passed a legacy bare-digits row: stored "123" matched upstream
// "act_123", the probe answered OK: true, and meta.Client.CreateCampaign then rejected that
// same stored value on its own accountIDRE (internal/platform/meta/client.go) — because the
// dispatch path hands the stored id to meta.AccountConfig untouched. That is precisely the
// "tests clean, fails on dispatch" shape this endpoint exists to remove, so the probe now
// holds the stored value to the rule dispatch will apply to it.
//
// trimMetaAccountPrefix stays on the comparison, but only the UPSTREAM side can now differ:
// the stored id is already canonical by the time membership is computed, so normalising
// changes nothing for a well-formed pair and merely keeps an enumerated bare-digits node id
// from reading as a different account.
func (d *MetaDispatcher) ProbeConnection(ctx context.Context, projectID string, platform model.Provider) error {
	client, res, err := d.resolveOwnedMetaDiscovery(ctx, projectID, platform)
	if err != nil {
		return err
	}
	subject := probeSubject{platform: platform, accountID: res.accountID}
	// Decided BEFORE the call, for the reason googleads.ProbeConnection states: deferring it
	// to probeMembership lets an inconclusive failure on the way to the enumeration answer
	// "meta could not be reached" about a connection that names no account to dispatch to,
	// pointing the operator at an outage instead of at the empty field on their own row.
	accountID := strings.TrimSpace(res.accountID)
	if accountID == "" {
		return subject.noAccountConfigured()
	}
	// The other pre-send guard, and decided from this row alone: a stored id that is not
	// act_<digits> cannot dispatch, because Dispatch passes it into meta.AccountConfig as
	// stored and CreateCampaign applies accountIDRE to it. Deciding it here rather than
	// leaving it to the membership comparison is what keeps a bare-digits row from being
	// reported healthy on the strength of a prefix-stripped match.
	if verr := meta.ValidateAccountID(accountID); verr != nil {
		return subject.accountIDNotUsable()
	}
	adAccounts, lerr := client.ListAdAccounts(ctx)
	if lerr != nil {
		return subject.probeClass(lerr, meta.ProbeCredentialRejected, meta.ProbeInconclusive, meta.ProbeNotSent)
	}
	reachable := make([]string, 0, len(adAccounts))
	for _, a := range adAccounts {
		reachable = append(reachable, a.ID)
	}
	return subject.probeMembership(reachable, trimMetaAccountPrefix)
}

// trimMetaAccountPrefix normalises a Meta ad account id to its bare numeric form, so the
// stored value and the enumerated one compare on identity rather than on formatting.
func trimMetaAccountPrefix(id string) string {
	return strings.TrimPrefix(strings.TrimSpace(id), "act_")
}

// ListAccounts discovers the ad accounts reachable via the project's stored, encrypted
// Meta connection credential, returning minimal identifying information (the act_-prefixed
// account id and a display label).
//
// It satisfies the service-side AccountLister interface, which Orchestrator.ReadAccounts
// type-asserts on the dispatcher for the requested platform; a platform whose dispatcher
// does not implement it gets ErrAccountsUnsupported and the ad platform is never contacted.
// The error contract of resolveMetaDiscoveryClient is what the endpoint's status mapping
// relies on.
func (d *MetaDispatcher) ListAccounts(ctx context.Context, projectID string, platform model.Provider) ([]model.AccessibleAccount, error) {
	client, err := d.resolveMetaDiscoveryClient(ctx, projectID, platform)
	if err != nil {
		return nil, err
	}
	adAccounts, lerr := client.ListAdAccounts(ctx)
	if lerr != nil {
		return nil, lerr
	}
	// make(..., 0, n) rather than a nil var: a token that legitimately reaches zero ad
	// accounts is an empty list, not an error, and the two must stay distinguishable at
	// the service boundary — Orchestrator.ReadAccounts rejects a nil result as a contract
	// violation precisely so an empty answer keeps its meaning.
	accounts := make([]model.AccessibleAccount, 0, len(adAccounts))
	for _, a := range adAccounts {
		accounts = append(accounts, model.AccessibleAccount{ID: a.ID, Label: metaAccountLabel(a)})
	}
	return accounts, nil
}

// ListAccountCampaignMetrics implements service.AccountMetricsReader for Meta, backing the
// account-monitor endpoint. It resolves the same credentials-only, account-agnostic client
// ListAccounts uses — the client is account-agnostic because the target accountID travels
// with the call rather than with the client config. It is NOT free to name a different
// account than the connection holds, however: requireMetaManagedAccount refuses that before
// any request is issued. The client's agnosticism and the request's scope are separate
// things, and an earlier version of this comment conflated them, describing the
// cross-account read this guard exists to prevent. It then reads every campaign visible on
// that account via meta.Client.ListAccountCampaigns.
//
// Credentials (#615): resolveMetaMonitorClient reads accountID with the stored row configured for
// it — the project's own, or the LF system row for the system account only — and
// Orchestrator.ReadAccountCampaignMetrics reduces the read to the project's own recorded
// campaigns. A project with no Meta connection of its own, monitoring an account the LF system
// row is not configured for, gets a 404 with no upstream call. See that resolver's doc comment,
// and GoogleAdsDispatcher.ListAccountCampaignMetrics (internal/dispatch/googleads.go) for the
// shared rationale.
func (d *MetaDispatcher) ListAccountCampaignMetrics(ctx context.Context, projectID string, platform model.Provider, accountID string, days int) ([]model.AccountCampaignMetrics, error) {
	read, err := d.ReadAccountMonitor(ctx, projectID, platform, accountID, days)
	if err != nil {
		return nil, err
	}
	return read.Rows, nil
}

var _ service.AccountMonitorReader = (*MetaDispatcher)(nil)

// ReadAccountMonitor implements service.AccountMonitorReader: ListAccountCampaignMetrics' read
// (the body of both, with every guard described above), plus the ad account's currency from the
// same insights read (meta.Client.ListAccountCampaignsWithCurrency) — no extra call.
func (d *MetaDispatcher) ReadAccountMonitor(ctx context.Context, projectID string, platform model.Provider, accountID string, days int) (*model.AccountMonitorRead, error) {
	// Validated up front, before any credential is resolved — mirrors googleads.ValidateCustomerID's
	// ordering (internal/dispatch/googleads.go): an unauthenticated malformed-id caller should never
	// cost a credential decrypt. The Goa design layer's Pattern already rejects a malformed id at
	// the HTTP boundary, but this dispatcher method is also reachable directly (e.g. tests or a
	// future non-HTTP caller), so it re-checks rather than trusting the caller.
	if err := meta.ValidateAccountID(accountID); err != nil {
		return nil, fmt.Errorf("%w: %w", domain.ErrAccountIDMalformed, err)
	}
	if err := validateMonitorDays(days); err != nil {
		return nil, err
	}
	// The resolved ROW is needed as well as the client: the account-scope check below
	// reads it to know which account the resolved row (the project's own, or the LF system
	// row for its configured account, #615) is bound to.
	client, res, err := d.resolveMetaMonitorClient(ctx, projectID, platform, accountID)
	if err != nil {
		return nil, err
	}
	// Before any request is issued: the account the caller named must be the one the
	// resolved row manages. See requireMetaManagedAccount.
	// The guard's trimmed return is what flows onward, not the caller's raw value: one
	// validated value, used once. See requireLinkedInManagedAccount's call site for why the
	// caller's string would only be safe by leaning on ValidateAccountID a second time.
	scopedAccountID, aerr := requireMetaManagedAccount(res, projectID, accountID)
	if aerr != nil {
		return nil, aerr
	}
	rows, currency, totals, lerr := client.ListAccountCampaignsWithTotals(ctx, scopedAccountID, days)
	if lerr != nil {
		// Defense in depth only, mirroring reddit.go's equivalent remap: reachable if
		// ListAccountCampaigns' own shape check ever diverges from ValidateAccountID's above it.
		if errors.Is(lerr, meta.ErrInvalidAccountID) {
			return nil, fmt.Errorf("%w: %w", domain.ErrAccountIDMalformed, lerr)
		}
		return nil, lerr
	}
	// The ad review read (Meta brief E4) runs only when there is a row to report it on.
	var review map[string]meta.AdReview
	if len(rows) > 0 {
		review = readMetaAdReview(ctx, client, projectID, scopedAccountID)
	}
	// So does the conversions read (#1183), over the days the rows' spend covers. The account-wide
	// totals sum every campaign it measured, as they do for delivery.
	var conversions map[string]float64
	if len(rows) > 0 {
		conversions = readMetaMonitorConversions(ctx, client, projectID, scopedAccountID, rows[0].MetricsSince, rows[0].MetricsUntil)
	}
	if totals != nil {
		for _, n := range conversions {
			totals.Add(0, 0, 0, &n)
		}
	}
	out := make([]model.AccountCampaignMetrics, 0, len(rows))
	for _, r := range rows {
		var conv *float64 // nil: not read, or no one countable result (meta.ReadAccountConversions)
		if n, ok := conversions[r.CampaignID]; ok && !r.FetchFailed {
			conv = &n
		}
		out = append(out, model.AccountCampaignMetrics{
			PlatformCampaignID: r.CampaignID,
			Name:               r.Name,
			Status:             r.Status,
			EffectiveStatus:    r.EffectiveStatus,
			Spend:              r.SpendUSD,
			Impressions:        r.Impressions,
			Clicks:             r.Clicks,
			Ctr:                r.Ctr,
			Conversions:        conv,
			BudgetDay:          r.DailyBudget,
			TotalBudget:        r.LifetimeBudget,
			StartDate:          r.StartDate,
			EndDate:            r.EndDate,
			MetricsWindowStart: r.MetricsSince,
			MetricsWindowEnd:   r.MetricsUntil,
			FetchFailed:        r.FetchFailed,
			FailureClass:       r.FailureClass,
		})
		applyMetaAdReview(&out[len(out)-1], review)
	}
	// totals is every Insights row of the window, campaigns the list or the status filter leave
	// out included (#784); the orchestrator publishes it on the account-wide read only.
	return &model.AccountMonitorRead{Rows: out, Currency: currency, AccountTotals: totals}, nil
}

// metaAccountLabel builds the string a picker shows for one ad account.
//
// It never returns "" for an account that has any identifying information: an account with
// no `name` falls back to its id, because a blank row in a picker is unpickable and the id
// is what actually gets stored. A KNOWN-BAD account_status is appended in parentheses so
// the user sees WHY the account they were about to choose will be refused by
// CreateCampaign's preflight — which reads the same map — rather than choosing it and
// meeting the refusal one step later, at dispatch, with no way back to this list.
//
// An unrecognized or absent status appends nothing. Meta omits account_status on accounts
// it will not report on, and treating absence as a defect would label a working account.
func metaAccountLabel(a meta.AdAccount) string {
	label := a.Name
	if label == "" {
		label = a.ID
	}
	if reason := a.StatusLabel(); reason != "" {
		label += " (" + reason + ")"
	}
	return label
}

// PreflightCreate refuses, before the create job exists, a metaConfig whose bidding cannot be
// created as asked (see metaBidPlan) or whose ads could not be published for want of the EU DSA
// disclosures or a well-formed Instagram id (checkMetaPublishIdentity). It never calls Meta, so
// every other outcome is ErrPreflightNotApplicable. A config that does not decode is otherwise left
// to Dispatch, except a wrong-typed `bidding` (checkBiddingShape). The bid plan and the identity
// check both run on a best-effort decode, so an unrelated wrong-typed field cannot let an EU target
// without disclosures, or an invalid bid, fail open into a 202.
func (d *MetaDispatcher) PreflightCreate(_ context.Context, _ string, _ model.Provider, config json.RawMessage) error {
	// A wrong-typed `bidding` is a synchronous 400 even though other type errors are not.
	if err := checkBiddingShape(config, "metaConfig"); err != nil {
		return err
	}
	// A wrong-typed identity field would decode to "" below and pass as absent, so it is refused
	// on its raw JSON type first (PR #414 review).
	if err := checkMetaStringFieldShape(config); err != nil {
		return err
	}
	// A wrong-typed advantageCreative ("true" as a string) would decode to false below and send
	// OPT_OUT where the caller meant OPT_IN, so it is refused on its raw JSON type first (#831).
	if err := checkMetaBoolFieldShape(config); err != nil {
		return err
	}
	// BEST-EFFORT decode (PR #332 review): encoding/json fills every field it can and skips a
	// field with the wrong type, so an unrelated broken field (a string budget) must not let an
	// invalid bidding fail open into a 202. The bid plan runs on what decoded; a field that did
	// not decode is its zero value, which no plan rule reads as a refusal. The decode error itself
	// stays "not applicable" — only bidding is promised as a synchronous 400.
	var cfg metaConfig
	_ = unmarshalPlatformConfig(config, "metaConfig", &cfg)
	plan, err := metaBidPlan(cfg)
	if err != nil {
		return err
	}
	// Launch readiness: a config whose ads Meta would create but never publish (an EU target with
	// no DSA disclosures, a one-sided disclosure pair, a malformed Instagram id) is a 400 here
	// rather than a job that "succeeds" into an unpublishable campaign.
	if err := checkMetaPublishIdentity(cfg); err != nil {
		return err
	}
	// The partner (#1224).
	if err := checkMetaPartner(cfg); err != nil {
		return err
	}
	// The call-to-action and conversion event (#550). A wrong-typed one is refused on its type by
	// checkMetaStringFieldShape above, so it is never read here as absent.
	if err := checkMetaCreativeOptions(cfg); err != nil {
		return err
	}
	// The dynamic creative (#1154): decoded on its own, since a wrong-typed one would decode to nil above
	// and pass as absent.
	dynamic, err := decodeMetaDynamicCreative(config)
	if err != nil {
		return err
	}
	if err := checkMetaDynamicCreative(cfg, dynamic); err != nil {
		return err
	}
	// The video variants (#550 gap 9): the gates, the ids' shape and no imageUrl alongside.
	if err := checkMetaVideoVariants(cfg); err != nil {
		return err
	}
	// The creative format (#550 gap 10): the gates and a carousel's cards.
	if err := checkMetaFormat(cfg); err != nil {
		return err
	}
	// The placements (#1145): decoded on their own, since a wrong-typed one would decode to nil above
	// and pass as absent.
	placements, err := decodeMetaPlacements(config)
	if err != nil {
		return err
	}
	if placements != nil {
		cfg.Placements = *placements
	}
	if err := checkMetaCreatePlacements(cfg); err != nil {
		return err
	}
	// The Stories image of a variant (#1167), on the placements decoded above.
	if err := checkMetaStoryImages(cfg); err != nil {
		return err
	}
	// The audience targeting (#550): a wrong-typed block would decode to nil above and pass as
	// absent, so it is decoded on its own first and a type error is a 400 too.
	t, err := decodeMetaTargeting(config)
	if err != nil {
		return err
	}
	if err := checkMetaTargeting(t, cfg.Placements, cfg.Objective); err != nil {
		return err
	}
	// The frequency cap (#550): decoded on its own for the same reason, then checked against the
	// best-effort objective.
	fc, err := decodeMetaFrequencyCap(config)
	if err != nil {
		return err
	}
	if err := checkMetaFrequencyCap(cfg.Objective, fc); err != nil {
		return err
	}
	// The attribution window (#964): decoded on its own for the same reason, then checked against
	// the best-effort objective.
	attr, err := decodeMetaAttributionSetting(config)
	if err != nil {
		return err
	}
	if err := checkMetaAttributionSetting(cfg.Objective, attr); err != nil {
		return err
	}
	// The ad schedule (#550): decoded on its own for the same reason, then checked against the
	// best-effort lifetimeBudget.
	sched, err := decodeMetaAdSchedule(config)
	if err != nil {
		return err
	}
	if err := checkMetaAdSchedule(cfg.LifetimeBudget, sched); err != nil {
		return err
	}
	// The spend cap and brand-safety block (#835): each decoded on its own for the same reason.
	spendCap, err := decodeMetaAmount(config, "spendCap")
	if err != nil {
		return err
	}
	if err := checkMetaSpendCap(spendCap); err != nil {
		return err
	}
	bs, err := decodeMetaBrandSafety(config)
	if err != nil {
		return err
	}
	if err := checkMetaBrandSafety(bs); err != nil {
		return err
	}
	// The special ad category (#1029): both lists decoded on their own for the same reason.
	categories, err := decodeMetaStringList(config, "specialAdCategories")
	if err != nil {
		return err
	}
	categoryCountries, err := decodeMetaStringList(config, "specialAdCategoryCountries")
	if err != nil {
		return err
	}
	if err := checkMetaSpecialAdCategories(categories, categoryCountries, t); err != nil {
		return err
	}
	// The cost cap (#1038): decoded on its own for the same reason, then checked against the
	// best-effort objective and budget.
	costCap, err := decodeMetaAmount(config, "costCap")
	if err != nil {
		return err
	}
	if err := checkMetaCostCap(cfg, costCap, sched, plan.manual()); err != nil {
		return err
	}
	// The campaign budget (#1205), type-checked by checkMetaBoolFieldShape above, on the options decoded above.
	if err := checkMetaCampaignBudget(cfg, sched, fc, spendCap); err != nil {
		return err
	}
	// The several ad sets (#1161): decoded on their own for the same reason, then every check above on
	// each entry.
	if cfg.AdSets, err = decodeMetaAdSets(config, cfg.CampaignBudget); err != nil {
		return err
	}
	if err := checkMetaAdSets(cfg, metaAdSetChecks{
		dynamicCreative: dynamic, categories: categories, categoryCountries: categoryCountries,
		costCap: costCap, adSchedule: sched, manualBid: plan.manual(),
	}); err != nil {
		return err
	}
	// The message ad (#1228), on the placements decoded above.
	if err := checkMetaMessageCreate(cfg); err != nil {
		return err
	}
	// The phone call ad (#1226), on the targeting and the ad sets decoded above.
	if err := checkMetaCallAd(cfg, t, cfg.AdSets, plan.manual()); err != nil {
		return err
	}
	// What the chosen optimization goal cannot be combined with (#1159), on the caps decoded above.
	if err := checkMetaGoalOptions(cfg, fc, costCap); err != nil {
		return err
	}
	// The minimum ROAS (#1187): decoded on its own for the same reason.
	minROAS, err := decodeMetaNumber(config, "minRoas", "a ratio of purchase value to spend")
	if err != nil {
		return err
	}
	if err := checkMetaMinROAS(cfg.OptimizationGoal, minROAS); err != nil {
		return err
	}
	// The Advantage+ creative opt-in (#831). A wrong-typed one is refused on its type by
	// checkMetaBoolFieldShape above, so it is never read here as false.
	if err := checkMetaAdvantageCreative(cfg); err != nil {
		return err
	}
	// The Advantage+ placements opt-in (#1037), type-checked the same way.
	if err := checkMetaAdvantagePlacements(cfg); err != nil {
		return err
	}
	// The Advantage+ campaign (#1233), type-checked the same way, on the targeting, categories and ad sets
	// decoded above.
	if err := checkMetaAdvantagePlus(cfg, t, categories); err != nil {
		return err
	}
	return domain.ErrPreflightNotApplicable
}

// metaStringConfigKeys are the string fields checkMetaStringFieldShape type-checks: the publish identity,
// and since #550 the call-to-action, conversion event, custom conversion (#1139), optimization goal, lead form, phone number (#1226), message app (#1228) and creative
// format, which would otherwise read as absent.
var metaStringConfigKeys = []string{"instagramUserId", "callToAction", "conversionEvent", "customConversionId", "dsaBeneficiary", "dsaPayor", "optimizationGoal", "leadFormId", "callPhoneNumber", "messageApp", "format", "boostPost", "boostInstagramMedia", "partnerPageId", "partnerInstagramUserId"}

// metaConfigFields returns metaConfig's raw fields and their keys, sorted so a refusal names the
// same key every time, for the type checks below. A config or metaConfig that does not parse as an
// object yields nothing: it is left to the decode.
func metaConfigFields(config json.RawMessage) (map[string]json.RawMessage, []string) {
	if len(config) == 0 {
		return nil, nil
	}
	var envelope map[string]json.RawMessage
	if json.Unmarshal(config, &envelope) != nil {
		return nil, nil
	}
	var platformCfg map[string]json.RawMessage
	if json.Unmarshal(envelope["metaConfig"], &platformCfg) != nil {
		return nil, nil
	}
	keys := make([]string, 0, len(platformCfg))
	for k := range platformCfg {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return platformCfg, keys
}

// metaBoolConfigKeys are the boolean fields checkMetaBoolFieldShape type-checks (#831, #1037, #1205, #1233).
var metaBoolConfigKeys = []string{"advantageCreative", "advantagePlacements", "campaignBudget", "advantagePlus"}

// checkMetaBoolFieldShape refuses a metaBoolConfigKeys field (matched case-insensitively, as
// encoding/json matches keys) whose raw JSON is neither a boolean nor null: the best-effort decode
// would read it as false. A config that does not parse is left to the decode.
func checkMetaBoolFieldShape(config json.RawMessage) error {
	platformCfg, keys := metaConfigFields(config)
	for _, k := range keys {
		for _, want := range metaBoolConfigKeys {
			var b bool
			if !strings.EqualFold(k, want) || isJSONNull(platformCfg[k]) || json.Unmarshal(platformCfg[k], &b) == nil {
				continue
			}
			return domain.WrapPreflightRefusal(fmt.Errorf("%w: metaConfig: %s must be a boolean", domain.ErrCreateConfigInvalid, quoteKey(k)))
		}
	}
	return nil
}

// decodeMetaTargeting decodes metaConfig.targeting on its own, so a wrong-typed block (or a
// wrong-typed field in it) is a synchronous refusal rather than an absent block — PreflightCreate's
// best-effort decode skips a field it cannot decode. See decodeMetaConfigObject.
func decodeMetaTargeting(config json.RawMessage) (*meta.AudienceTargeting, error) {
	return decodeMetaConfigObject[meta.AudienceTargeting](config, "targeting",
		"ageMin, ageMax (integers), genders, customAudiences, excludedCustomAudiences (string lists), advantageAudience (boolean), locales (an integer list), devicePlatforms, interests, regions, cities, behaviors, workPositions, userOs, zips, geoMarkets, excludedRegions and excludedCities (string lists), cityRadius (an object of distance, an integer, and unit, a string), customLocations (a list of objects of latitude and longitude, numbers, distance, an integer, and unit, a string), narrow (a list of objects of interests, behaviors and workPositions, string lists)")
}

// decodeMetaPlacements decodes metaConfig.placements on its own, for the same reason as
// decodeMetaTargeting.
func decodeMetaPlacements(config json.RawMessage) (*meta.Placement, error) {
	return decodeMetaConfigObject[meta.Placement](config, "placements", "booleans, one per placement")
}

// decodeMetaFrequencyCap decodes metaConfig.frequencyCap on its own, for the same reason as
// decodeMetaTargeting.
func decodeMetaFrequencyCap(config json.RawMessage) (*meta.FrequencyCap, error) {
	return decodeMetaConfigObject[meta.FrequencyCap](config, "frequencyCap", "maxImpressions and intervalDays (integers)")
}

// decodeMetaAttributionSetting decodes metaConfig.attributionSetting on its own, for the same reason
// as decodeMetaTargeting.
func decodeMetaAttributionSetting(config json.RawMessage) (*meta.AttributionSetting, error) {
	return decodeMetaConfigObject[meta.AttributionSetting](config, "attributionSetting", "clickThroughDays, viewThroughDays and engagedViewDays (integers)")
}

// decodeMetaAdSchedule decodes metaConfig.adSchedule on its own, for the same reason as
// decodeMetaTargeting.
func decodeMetaAdSchedule(config json.RawMessage) (*meta.AdSchedule, error) {
	return decodeMetaConfigObject[meta.AdSchedule](config, "adSchedule", "days (an integer list), startMinute and endMinute (integers)")
}

// decodeMetaConfigObject decodes the object at metaConfig.<key> on its own, so a wrong-typed object
// (or a wrong-typed field in it) is a synchronous refusal naming shape rather than an absent object.
// A config that is not an object envelope, or has no metaConfig object, is left to Dispatch. The key
// is matched case-insensitively, as encoding/json matches it; null is absent.
func decodeMetaConfigObject[T any](config json.RawMessage, key, shape string) (*T, error) {
	if len(config) == 0 {
		return nil, nil
	}
	var envelope map[string]json.RawMessage
	if json.Unmarshal(config, &envelope) != nil {
		return nil, nil
	}
	var platformCfg map[string]json.RawMessage
	if json.Unmarshal(envelope["metaConfig"], &platformCfg) != nil {
		return nil, nil
	}
	keys := make([]string, 0, len(platformCfg))
	for k := range platformCfg {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var out *T
	var seen []string
	for _, k := range keys {
		if !strings.EqualFold(k, key) {
			continue
		}
		// Two case-variant keys would be read by Dispatch's encoding/json in DOCUMENT order, which
		// this map cannot see, so the pre-check could judge a different object than the job sends.
		if seen = append(seen, quoteKey(k)); len(seen) > 1 {
			return nil, domain.WrapPreflightRefusal(fmt.Errorf("%w: metaConfig: more than one %s key (%s); send exactly one", domain.ErrCreateConfigInvalid, key, strings.Join(seen, ", ")))
		}
		if isJSONNull(platformCfg[k]) {
			continue
		}
		var got T
		if err := json.Unmarshal(platformCfg[k], &got); err != nil {
			return nil, domain.WrapPreflightRefusal(fmt.Errorf("%w: metaConfig: %s must be an object of %s", domain.ErrCreateConfigInvalid, quoteKey(k), shape))
		}
		out = &got
	}
	return out, nil
}

// checkMetaStringFieldShape refuses a metaConfig whose instagramUserId, dsaBeneficiary, dsaPayor,
// callToAction, conversionEvent, customConversionId or format is present with a non-string JSON type (null is absent, as encoding/json reads it). PreflightCreate
// decodes best-effort and ignores type errors, so without this `"instagramUserId": true` or
// `"dsaBeneficiary": 1` on an EU target would read as absent and fail open into a 202 — then fail
// the job on Dispatch's strict decode. Keys are matched case-insensitively, as encoding/json
// matches them. A config that is not an object envelope is left to Dispatch.
//
// pixelId and leadFormId are checked only beside a customConversionId (#1139), which refuses both: a
// wrong-typed one would decode to "" and skip that 400. Without one they are left to Dispatch.
func checkMetaStringFieldShape(config json.RawMessage) error {
	platformCfg, keys := metaConfigFields(config)
	customConversion := false
	for _, k := range keys {
		var id string
		if strings.EqualFold(k, "customConversionId") && json.Unmarshal(platformCfg[k], &id) == nil && strings.TrimSpace(id) != "" {
			customConversion = true
		}
	}
	for _, k := range keys {
		wants := metaStringConfigKeys
		if customConversion {
			wants = append([]string{"pixelId", "leadFormId"}, wants...)
		}
		for _, want := range wants {
			if !strings.EqualFold(k, want) {
				continue
			}
			raw := platformCfg[k]
			var str string
			if isJSONNull(raw) || json.Unmarshal(raw, &str) == nil {
				continue
			}
			return domain.WrapPreflightRefusal(fmt.Errorf("%w: metaConfig: %s must be a string", domain.ErrCreateConfigInvalid, quoteKey(k)))
		}
		// variants[].videoAssetId (#550 gap 9), linkUrl (#1032) and the Stories image (#1167): a
		// wrong-typed one would decode to "" here, skip its gate and its 400, and fail the job only in Dispatch's strict decode.
		if strings.EqualFold(k, "variants") {
			var variants []map[string]json.RawMessage
			if json.Unmarshal(platformCfg[k], &variants) != nil {
				continue
			}
			for i, v := range variants {
				hasVideo, badImage := false, false
				for vk, vraw := range v {
					var str string
					wrongType := !isJSONNull(vraw) && json.Unmarshal(vraw, &str) != nil
					switch {
					case strings.EqualFold(vk, "videoAssetId"):
						if wrongType {
							return domain.WrapPreflightRefusal(fmt.Errorf("%w: metaConfig.variants[%d].videoAssetId must be a string", domain.ErrCreateConfigInvalid, i))
						}
						hasVideo = hasVideo || strings.TrimSpace(str) != ""
					case strings.EqualFold(vk, "linkUrl"):
						if wrongType {
							return domain.WrapPreflightRefusal(fmt.Errorf("%w: metaConfig.variants[%d].linkUrl must be a string", domain.ErrCreateConfigInvalid, i))
						}
					case strings.EqualFold(vk, "storyImageAssetId"), strings.EqualFold(vk, "storyImageUrl"): // #1167
						if wrongType {
							return domain.WrapPreflightRefusal(fmt.Errorf("%w: metaConfig.variants[%d].%s must be a string", domain.ErrCreateConfigInvalid, i, quoteKey(vk)))
						}
					case strings.EqualFold(vk, "imageAssetId"):
						badImage = badImage || wrongType
					}
				}
				// The same hole for a video's thumbnail (#1031).
				if hasVideo && badImage {
					return domain.WrapPreflightRefusal(fmt.Errorf("%w: metaConfig.variants[%d].imageAssetId must be a string", domain.ErrCreateConfigInvalid, i))
				}
			}
		}
	}
	return nil
}

// checkMetaPublishIdentity applies meta.CheckPublishIdentity to the decoded config. It works on a
// copy, so the config the client later receives is the caller's as given; the client normalizes it
// the same way.
func checkMetaPublishIdentity(cfg metaConfig) error {
	return meta.CheckPublishIdentity(&meta.PublishIdentity{
		GeoTargets:      cfg.GeoTargets,
		InstagramUserID: cfg.InstagramUserID,
		DSABeneficiary:  cfg.DSABeneficiary,
		DSAPayor:        cfg.DSAPayor,
	})
}

// metaBidPlan resolves metaConfig's bidding choice. Manual bidding is a LINK-CLICK bid cap on the
// ad set — the only Meta shape the bid lever reads as a max cost per click — so it needs an
// objective whose ad set optimizes for LINK_CLICKS (traffic, or leads, which runs as traffic here;
// meta.ManualBidSupported), and at most two decimal places: every currency this service can encode
// has a minor-unit scale of 100 or 1, so a third decimal is never a whole minor unit. Whether a
// two-decimal amount is a whole unit of a ZERO-decimal currency (JPY) is known only after Meta
// reports the account's currency, so the client checks that before its first mutating call.
func metaBidPlan(cfg metaConfig) (bidPlan, error) {
	const key = "metaConfig"
	plan, err := resolveBidding(key, cfg.Bidding)
	if err != nil || !plan.manual() {
		return plan, err
	}
	if !meta.ManualBidSupported(cfg.Objective) {
		return bidPlan{}, biddingInvalid(key, "manual bidding is a cost-per-link-click bid cap, which needs the traffic or leads objective; use automatic bidding for this objective")
	}
	// An instant-form lead ad set optimizes for LEAD_GENERATION, not link clicks (#550, gap 8).
	if strings.TrimSpace(cfg.LeadFormID) != "" {
		return bidPlan{}, biddingInvalid(key, "manual bidding is a cost-per-link-click bid cap, which an Instant Form lead ad (leadFormId) cannot carry; use automatic bidding")
	}
	// Nor does a phone call ad set (#1226).
	if strings.TrimSpace(cfg.CallPhoneNumber) != "" {
		return bidPlan{}, biddingInvalid(key, "manual bidding is a cost-per-link-click bid cap, which a phone call ad (callPhoneNumber) cannot carry; use automatic bidding")
	}
	// Nor does a website leads ad set, which optimizes for the conversion event (#1134) or the custom
	// conversion (#1139).
	if meta.IsWebsiteLeads(cfg.Objective, cfg.ConversionEvent, cfg.CustomConversionID) {
		return bidPlan{}, biddingInvalid(key, "manual bidding is a cost-per-link-click bid cap, which a website leads campaign (objective leads with conversionEvent or customConversionId) cannot carry; use automatic bidding")
	}
	// The cap is per LINK CLICK, so the ad set must optimize for link clicks too (#550, gap 11).
	if g := strings.TrimSpace(cfg.OptimizationGoal); g != "" && !strings.EqualFold(g, meta.OptimizationLinkClicks) {
		return bidPlan{}, biddingInvalid(key, "manual bidding is a cost-per-link-click bid cap, which needs the LINK_CLICKS optimization goal; use automatic bidding with optimizationGoal %s", domain.CallerValue(g))
	}
	if _, ok := exactScaled(plan.amount, 100); !ok {
		return bidPlan{}, biddingInvalid(key, "bidAmount %s has more than two decimal places, which is not a whole minor unit of any ad account currency; it is refused rather than rounded", formatBid(plan.amount))
	}
	// Meta's daily-budget minimum for a click-billed bid cap (5 x bid_amount) is NOT checked here:
	// it is a comparison of ENCODED minor units, and the minor-unit scale depends on the account
	// currency, which only the client's account preflight knows (in JPY a 4.6 budget encodes to 5
	// and satisfies 5 x 1, while a hundredths comparison here would refuse it — PR #332 review).
	// The client refuses it before its first mutating call (meta.BidCapDailyBudgetMultiple).
	return plan, nil
}
