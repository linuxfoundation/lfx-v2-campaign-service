// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"fmt"
	"os"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/linkedin"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// LinkedIn Video views campaigns (#1000): linkedInConfig.objective "video_views" creates a video
// campaign under VIDEO_VIEW / MAX_VIDEO_VIEW, costType CPV. The value rules live once, in
// linkedin.ValidateVideoViews; this file adds the deployment gate and turns a refusal into the
// synchronous 400 shape.

// linkedinObjectiveVideoViews is the linkedInConfig.objective spelling of VIDEO_VIEW.
const linkedinObjectiveVideoViews = "video_views"

// linkedinVideoViewsEnabled reports whether this deployment opted in. Read per call so it flips
// without a rebuild. Off by default: no VIDEO_VIEW campaign has been created on a live account yet
// (the probe is on #1000).
func linkedinVideoViewsEnabled() bool {
	return os.Getenv(constants.EnvLinkedInAdsVideoViewsEnabled) == "true"
}

// linkedinVideoViewsObjective resolves objective "video_views": refused while the gate is off, then
// by linkedin.ValidateVideoViews (a video create, automatic bidding, no target cost). A video create
// names a videoAssetId on its first variant (trimmed, as the variant checks read it, so a blank id
// is an image create here too); a mix of video and image variants is refused by the variant
// checks. A format the service does not know is left to linkedinFormat.
func linkedinVideoViewsObjective(cfg linkedinConfig, plan bidPlan) (string, error) {
	if !linkedinVideoViewsEnabled() {
		env := constants.EnvLinkedInAdsVideoViewsEnabled
		return "", domain.WrapPreflightRefusal(fmt.Errorf(
			"%w: linkedInConfig.objective \"video_views\" is disabled on this deployment (%s is not \"true\"); omit it, or ask an operator to set %s to \"true\"",
			domain.ErrCreateConfigInvalid, env, env))
	}
	format, err := linkedin.NormalizeFormat(cfg.Format)
	if err != nil {
		return linkedin.ObjectiveVideoView, nil
	}
	video := len(cfg.Variants) > 0 && strings.TrimSpace(cfg.Variants[0].VideoAssetID) != ""
	if err := linkedin.ValidateVideoViews(format, video, plan.amount, plan.targetCost); err != nil {
		return "", domain.WrapPreflightRefusal(fmt.Errorf("%w: linkedInConfig.objective \"video_views\": %w", domain.ErrCreateConfigInvalid, err))
	}
	return linkedin.ObjectiveVideoView, nil
}
