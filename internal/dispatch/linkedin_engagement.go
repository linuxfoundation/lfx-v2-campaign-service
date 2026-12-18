// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"fmt"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/linkedin"
)

// linkedinEngagementObjective resolves linkedInConfig.objective "engagement" (#836): LinkedIn's
// Engagement objective for an image, video or carousel create — objectiveType ENGAGEMENT,
// optimizationTargetType MAX_CLICK ("Engagement clicks"), costType CPM, automatic bidding only.
// See linkedin/engagement.go for the LinkedIn sources and the decision. Refused before any job or
// request: a manual bid, and format "text" or "boost". A target cost is refused by
// linkedinObjective before this runs.
//
// A document create (#665) is left to linkedinDocumentFormat, unchanged: its objective is omitted
// (ENGAGEMENT / MAX_REACH) or "lead_generation", so "engagement" stays refused there. A format the
// service does not know is left to linkedinFormat, which names the accepted ones.
func linkedinEngagementObjective(cfg linkedinConfig, plan bidPlan) (string, error) {
	format, err := linkedin.NormalizeFormat(cfg.Format)
	if err != nil || format == linkedin.FormatDocument {
		return linkedin.ObjectiveEngagement, nil
	}
	if err := linkedin.ValidateEngagement(format, plan.amount, 0); err != nil {
		return "", domain.WrapPreflightRefusal(fmt.Errorf("%w: linkedInConfig.objective \"engagement\": %w", domain.ErrCreateConfigInvalid, err))
	}
	return linkedin.ObjectiveEngagement, nil
}
