// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"os"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// checkMetaStoryImages refuses a variant's storyImageAssetId or storyImageUrl (#1167) while
// META_STORY_IMAGE_ENABLED is not exactly "true" (read per call), and otherwise one
// meta.CheckStoryImages refuses. The client checks again, with the images' bytes.
func checkMetaStoryImages(cfg metaConfig) error {
	field := ""
	for _, v := range cfg.Variants {
		if field = meta.StoryImageField(v); field != "" {
			break
		}
	}
	if field == "" {
		return nil
	}
	if os.Getenv(constants.EnvMetaStoryImageEnabled) != "true" {
		return metaCreativeOptionDisabled("variants[]."+field, constants.EnvMetaStoryImageEnabled)
	}
	in := meta.CampaignInput{
		Variants: cfg.Variants, Format: cfg.Format, Objective: cfg.Objective, LeadFormID: cfg.LeadFormID,
		Placements: metaPlacements(cfg),
	}
	if cfg.AdvantageCreative {
		in.CreativeEnrollment = meta.EnrollOptIn
	}
	return meta.CheckStoryImages(in)
}
