// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"encoding/json"
	"os"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// checkMetaBoost reports whether cfg promotes an existing post, and refuses a boostInstagramMedia (#1202)
// while META_BOOST_INSTAGRAM_ENABLED is not exactly "true", a boostPost, or format "boost" without a
// boostInstagramMedia (#1136), while META_BOOST_POST_ENABLED is not (both read per call), and otherwise
// what meta.CheckBoost refuses. Which Page or Instagram account the post belongs to and whether it can
// be promoted is the client's to check, in the job.
func checkMetaBoost(cfg metaConfig) (bool, error) {
	boost := meta.IsBoostFormat(cfg.Format)
	if !boost && cfg.BoostPost == "" && cfg.BoostInstagramMedia == "" {
		return false, nil
	}
	if cfg.BoostInstagramMedia != "" && os.Getenv(constants.EnvMetaBoostInstagramEnabled) != "true" {
		return boost, metaCreativeOptionDisabled("boostInstagramMedia", constants.EnvMetaBoostInstagramEnabled)
	}
	if (cfg.BoostPost != "" || cfg.BoostInstagramMedia == "") && os.Getenv(constants.EnvMetaBoostPostEnabled) != "true" {
		field := "boostPost"
		if boost {
			field = `format "boost"`
		}
		return boost, metaCreativeOptionDisabled(field, constants.EnvMetaBoostPostEnabled)
	}
	plan, err := resolveBidding("metaConfig", cfg.Bidding)
	if err != nil {
		return boost, err
	}
	in := meta.CampaignInput{
		Format: cfg.Format, BoostPost: cfg.BoostPost, BoostInstagramMedia: cfg.BoostInstagramMedia,
		InstagramUserID: cfg.InstagramUserID, Placements: metaPlacements(cfg), Variants: cfg.Variants, Objective: cfg.Objective,
		LeadFormID: cfg.LeadFormID, CallToAction: cfg.CallToAction, ConversionEvent: cfg.ConversionEvent,
		CustomConversionID: cfg.CustomConversionID, PixelID: cfg.PixelID, BidCap: plan.amount,
	}
	if cfg.AdvantageCreative {
		in.CreativeEnrollment = meta.EnrollOptIn
	}
	return boost, meta.CheckBoost(in)
}

// metaIsBoost reports whether campaign was created to promote an existing post, by its create result or
// its config snapshot (update-campaign can replace the snapshot).
func metaIsBoost(campaign *model.Campaign) bool {
	for _, raw := range [][]byte{campaign.Result, campaign.ConfigSnapshot} {
		var rec struct{ Format string }
		if json.Unmarshal(raw, &rec) == nil && meta.IsBoostFormat(rec.Format) {
			return true
		}
	}
	return false
}
