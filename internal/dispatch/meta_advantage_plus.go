// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"os"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// checkMetaAdvantagePlus refuses metaConfig.advantagePlus true (#1233) while META_ADVANTAGE_PLUS_ENABLED is
// not exactly "true" (read per call), and otherwise what meta.CheckAdvantagePlus refuses. The settings it
// needs keep their own gates. PreflightCreate decodes targeting and categories on their own, Dispatch reads
// them from the config; cfg.AdSets is decodeMetaAdSets's in both.
func checkMetaAdvantagePlus(cfg metaConfig, targeting *meta.AudienceTargeting, categories []string) error {
	if !cfg.AdvantagePlus {
		return nil
	}
	if os.Getenv(constants.EnvMetaAdvantagePlusEnabled) != "true" {
		return metaCreativeOptionDisabled(meta.FieldAdvantagePlus, constants.EnvMetaAdvantagePlusEnabled)
	}
	return meta.CheckAdvantagePlus(meta.CampaignInput{
		AdvantagePlus: true, Objective: cfg.Objective, CampaignBudget: cfg.CampaignBudget, Placements: metaPlacements(cfg),
		Targeting: targeting, AdSets: cfg.AdSets, SpecialAdCategories: categories, LeadFormID: cfg.LeadFormID,
		ConversionEvent: cfg.ConversionEvent, CustomConversionID: cfg.CustomConversionID, CallPhoneNumber: cfg.CallPhoneNumber,
	})
}
