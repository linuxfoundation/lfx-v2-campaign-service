// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/linkedin"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// LinkedIn Brand awareness campaigns (#983): linkedInConfig.objective "brand_awareness" with the
// required linkedInConfig.awarenessGoal, "reach" (MAX_REACH) or "impressions" (MAX_IMPRESSION).
// The value rules live once, in linkedin.ValidateBrandAwareness; this file adds the deployment gate
// and the JSON-type check, and turns a refusal into the synchronous 400 shape.

// linkedinObjectiveBrandAwareness is the linkedInConfig.objective spelling of BRAND_AWARENESS.
const linkedinObjectiveBrandAwareness = "brand_awareness"

// linkedinBrandAwarenessEnabled reports whether this deployment opted in. Read per call so it flips
// without a rebuild. Off by default: no BRAND_AWARENESS campaign has been created on a live account
// yet (the probe is on #983).
func linkedinBrandAwarenessEnabled() bool {
	return os.Getenv(constants.EnvLinkedInAdsBrandAwarenessEnabled) == "true"
}

// brandAwarenessDisabled is the refusal while the gate is off, naming what the caller sent.
func brandAwarenessDisabled(what string) error {
	env := constants.EnvLinkedInAdsBrandAwarenessEnabled
	return domain.WrapPreflightRefusal(fmt.Errorf(
		"%w: linkedInConfig.%s disabled on this deployment (%s is not \"true\"); omit it, or ask an operator to set %s to \"true\"",
		domain.ErrCreateConfigInvalid, what, env, env))
}

// linkedinBrandAwarenessObjective resolves objective "brand_awareness": refused while the gate is
// off, then by linkedin.ValidateBrandAwareness (the goal, the format, automatic bidding, no target
// cost). A format the service does not know is left to linkedinFormat, which names the accepted
// ones.
func linkedinBrandAwarenessObjective(cfg linkedinConfig, plan bidPlan) (string, error) {
	if !linkedinBrandAwarenessEnabled() {
		return "", brandAwarenessDisabled("objective \"brand_awareness\" is")
	}
	format, err := linkedin.NormalizeFormat(cfg.Format)
	if err != nil {
		return linkedin.ObjectiveBrandAwareness, nil
	}
	if err := linkedin.ValidateBrandAwareness(format, cfg.AwarenessGoal, plan.amount, plan.targetCost); err != nil {
		return "", domain.WrapPreflightRefusal(fmt.Errorf("%w: linkedInConfig.objective \"brand_awareness\": %w", domain.ErrCreateConfigInvalid, err))
	}
	return linkedin.ObjectiveBrandAwareness, nil
}

// linkedinAwarenessGoal returns linkedInConfig.awarenessGoal for the client. A goal named with any
// other objective is refused rather than dropped, and so is any goal while the gate is off. ""
// (omitted, or null) with another objective is the create unchanged.
func linkedinAwarenessGoal(cfg linkedinConfig) (string, error) {
	if cfg.AwarenessGoal == "" {
		return "", nil
	}
	if !linkedinBrandAwarenessEnabled() {
		return "", brandAwarenessDisabled(linkedin.FieldAwarenessGoal + " is")
	}
	if cfg.Objective != linkedinObjectiveBrandAwareness {
		return "", domain.WrapPreflightRefusal(fmt.Errorf("%w: linkedInConfig.%s is used only with objective \"brand_awareness\"",
			domain.ErrCreateConfigInvalid, linkedin.FieldAwarenessGoal))
	}
	return cfg.AwarenessGoal, nil
}

// checkAwarenessGoalShape refuses an awarenessGoal that is not a JSON string, or is "", so a wrong
// type or an empty value is the synchronous 400 rather than one the decode reads as omitted (and a
// goal sent with another objective would then be dropped). null counts as absent, as encoding/json
// reads it. The key is matched case-insensitively, as encoding/json
// matches it.
func checkAwarenessGoalShape(config json.RawMessage) error {
	var envelope map[string]json.RawMessage
	if json.Unmarshal(config, &envelope) != nil {
		return nil
	}
	var platformCfg map[string]json.RawMessage
	if json.Unmarshal(envelope["linkedInConfig"], &platformCfg) != nil {
		return nil
	}
	for k, raw := range platformCfg {
		if !strings.EqualFold(k, linkedin.FieldAwarenessGoal) || isJSONNull(raw) {
			continue
		}
		var s string
		if json.Unmarshal(raw, &s) != nil || s == "" {
			return domain.WrapPreflightRefusal(fmt.Errorf("%w: linkedInConfig.%s: must be %q or %q",
				domain.ErrCreateConfigInvalid, linkedin.FieldAwarenessGoal, linkedin.AwarenessGoalReach, linkedin.AwarenessGoalImpressions))
		}
	}
	return nil
}
