// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"os"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// checkMetaPartner refuses a partnerPageId or partnerInstagramUserId (#1224) while
// META_PARTNERSHIP_ADS_ENABLED is not exactly "true" (read per call), and otherwise what
// meta.NormalizePartner refuses. That the partner is not the connection's own Page is the client's to
// check, in the job.
func checkMetaPartner(cfg metaConfig) error {
	for _, f := range []struct{ field, id string }{
		{"partnerPageId", cfg.PartnerPageID}, {"partnerInstagramUserId", cfg.PartnerInstagramUserID},
	} {
		if strings.TrimSpace(f.id) != "" && os.Getenv(constants.EnvMetaPartnershipAdsEnabled) != "true" {
			return metaCreativeOptionDisabled(f.field, constants.EnvMetaPartnershipAdsEnabled)
		}
	}
	_, _, err := meta.NormalizePartner(meta.CampaignInput{
		PartnerPageID: cfg.PartnerPageID, PartnerInstagramUserID: cfg.PartnerInstagramUserID,
		InstagramUserID: cfg.InstagramUserID, Format: cfg.Format,
	}, "")
	return err
}
