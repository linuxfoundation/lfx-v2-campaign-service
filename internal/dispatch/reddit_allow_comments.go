// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// Comments on the authored post (#852): redditConfig.allowComments, sent as the allow_comments of
// the post this service authors for the ad (image, video, carousel or text) in place of the fixed false.
// This file adds the deployment gate and the JSON-type check, and turns a refusal into the
// synchronous 400 shape ("invalid campaign config: redditConfig.allowComments: ...").

// fieldAllowComments is the redditConfig key a refusal names.
const fieldAllowComments = "allowComments"

// redditAllowCommentsEnabled reports whether this deployment opted in. Read per call, like
// redditPlacementTargetingEnabled, so it flips without a rebuild.
func redditAllowCommentsEnabled() bool {
	return os.Getenv(constants.EnvRedditAllowCommentsEnabled) == "true"
}

// checkRedditAllowComments refuses an allowComments that is set while the deployment gate is off,
// or set beside a postUrl. It counts as set when present with a boolean value, false included: the
// gate never depends on whether the value happens to equal the default. With a postUrl the ad runs
// an existing post this service does not change, so the choice would be silently dropped; it is
// refused instead. Every refusal is a domain.ErrCreateConfigInvalid (a 400 from PreflightCreate)
// wrapped as a PreflightRefusal (a job that reached Dispatch copies it verbatim).
func checkRedditAllowComments(cfg redditConfig) error {
	if cfg.AllowComments == nil {
		return nil
	}
	if !redditAllowCommentsEnabled() {
		env := constants.EnvRedditAllowCommentsEnabled
		return domain.WrapPreflightRefusal(fmt.Errorf(
			"%w: redditConfig: %s disabled on this deployment (%s is not \"true\"); omit %s, or ask an operator to set %s to \"true\"",
			domain.ErrCreateConfigInvalid, fieldAllowComments, env, fieldAllowComments, env))
	}
	if strings.TrimSpace(cfg.PostURL) != "" {
		return domain.WrapPreflightRefusal(fmt.Errorf(
			"%w: redditConfig.%s: applies only to a post this service authors (imageUrl, imageAssetId, a video, a carousel or textBody); omit it with postUrl, whose post is not changed",
			domain.ErrCreateConfigInvalid, fieldAllowComments))
	}
	return nil
}

// checkRedditAllowCommentsShape refuses an allowComments that is not a boolean, so a wrong type is
// the synchronous 400 rather than a job failure (encoding/json would otherwise fail the whole
// redditConfig decode, which PreflightCreate leaves to Dispatch). null counts as absent, as
// encoding/json reads it. The key is matched case-insensitively, as encoding/json matches it.
func checkRedditAllowCommentsShape(config json.RawMessage) error {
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
		if !strings.EqualFold(k, fieldAllowComments) || isJSONNull(raw) {
			continue
		}
		var b bool
		if json.Unmarshal(raw, &b) != nil {
			return domain.WrapPreflightRefusal(fmt.Errorf("%w: redditConfig.%s: must be true or false", domain.ErrCreateConfigInvalid, fieldAllowComments))
		}
	}
	return nil
}
