// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"os"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// checkMetaMessageAd refuses a metaConfig.messageApp (#1228) while META_MESSAGE_ADS_ENABLED is not exactly
// "true" (read per call), and otherwise one meta.NormalizeMessageAd refuses. It returns the app.
func checkMetaMessageAd(cfg metaConfig) (string, error) {
	if strings.TrimSpace(cfg.MessageApp) == "" {
		return "", nil
	}
	if os.Getenv(constants.EnvMetaMessageAdsEnabled) != "true" {
		return "", metaCreativeOptionDisabled(meta.FieldMessageApp, constants.EnvMetaMessageAdsEnabled)
	}
	return meta.NormalizeMessageAd(meta.CampaignInput{
		Objective: cfg.Objective, MessageApp: cfg.MessageApp, Format: cfg.Format, DynamicCreative: cfg.DynamicCreative,
		CallToAction: cfg.CallToAction, Placements: metaPlacements(cfg),
	})
}

// checkMetaMessageCreate is checkMetaMessageAd plus the rules about the ads, which the audience estimate
// does not read.
func checkMetaMessageCreate(cfg metaConfig) error {
	app, err := checkMetaMessageAd(cfg)
	if err != nil {
		return err
	}
	return meta.CheckMessageCreatives(app, cfg.InstagramUserID, cfg.Variants)
}
