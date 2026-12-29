// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// Reddit text (free-form) ads (#1215): redditConfig.textBody, authored as one TEXT post and one ad. Everything after the
// post is the image path, unchanged.

// redditTextAdsEnabled reports whether this deployment opted in. Read per call, like the other REDDIT_* gates.
func redditTextAdsEnabled() bool {
	return os.Getenv(constants.EnvRedditTextAdsEnabled) == "true"
}

// redditTextInvalid is the refusal shape: an ErrCreateConfigInvalid (a 400 from PreflightCreate) wrapped as a
// PreflightRefusal (a job that reached Dispatch copies it).
func redditTextInvalid(format string, args ...any) error {
	return domain.WrapPreflightRefusal(fmt.Errorf("%w: redditConfig: %s", domain.ErrCreateConfigInvalid, fmt.Sprintf(format, args...)))
}

// checkRedditTextChoice applies the text post rules, shared by PreflightCreate (synchronous 400) and Dispatch. It
// returns the trimmed body, or "" when textBody is absent or null. The deployment gate is checked first, and a blank
// textBody is supplied, not absent: read as absent, the create would go on with no creative at all.
func checkRedditTextChoice(cfg redditConfig) (string, error) {
	if cfg.TextBody == nil {
		return "", nil
	}
	if !redditTextAdsEnabled() {
		env := constants.EnvRedditTextAdsEnabled
		return "", redditTextInvalid("text ads are disabled on this deployment (%s is not \"true\"); omit %s, or ask an operator to set %s to \"true\"", env, reddit.FieldTextBody, env)
	}
	if strings.TrimSpace(cfg.PostURL) != "" || strings.TrimSpace(cfg.ImageURL) != "" || strings.TrimSpace(cfg.ImageAssetID) != "" ||
		strings.TrimSpace(cfg.VideoAssetID) != "" || strings.TrimSpace(cfg.ThumbnailAssetID) != "" || cfg.CarouselCards != nil {
		return "", redditTextInvalid("%s cannot be combined with postUrl, imageUrl, imageAssetId, videoAssetId, thumbnailAssetId or carouselCards", reddit.FieldTextBody)
	}
	if cfg.Objective == "video_views" {
		return "", redditTextInvalid("%s cannot be used with objective \"video_views\", which needs a video", reddit.FieldTextBody)
	}
	if redditAdPerVariantEnabled() && len(cfg.Variants) >= 2 {
		// One ad per variant (#549 gap 6) is image-only, so the other variants must not be silently dropped.
		return "", redditTextInvalid("%s authors one post and one ad; one ad per variant applies to image posts only, so supply at most one variant", reddit.FieldTextBody)
	}
	body, err := reddit.NormalizeTextBody(*cfg.TextBody)
	if err != nil {
		return "", redditTextInvalid("%s", err.Error())
	}
	return body, nil
}

// checkRedditTextShape refuses, on the raw config, a non-null textBody that is not a string. The best-effort decode in
// PreflightCreate would otherwise read it as absent and skip the gate and its 400.
func checkRedditTextShape(config json.RawMessage) error {
	if len(config) == 0 {
		return nil
	}
	var envelope map[string]json.RawMessage
	if json.Unmarshal(config, &envelope) != nil {
		return nil
	}
	var platformCfg map[string]json.RawMessage
	if json.Unmarshal(envelope["redditConfig"], &platformCfg) != nil {
		return nil
	}
	for k, raw := range platformCfg {
		if !strings.EqualFold(k, reddit.FieldTextBody) || isJSONNull(raw) {
			continue
		}
		var s string
		if json.Unmarshal(raw, &s) != nil {
			return domain.WrapPreflightRefusal(fmt.Errorf("%w: redditConfig.%s: must be a string", domain.ErrCreateConfigInvalid, reddit.FieldTextBody))
		}
	}
	return nil
}
