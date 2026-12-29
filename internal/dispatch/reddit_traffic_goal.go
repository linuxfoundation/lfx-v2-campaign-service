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

// The traffic goal (#942): redditConfig.trafficGoal, sent as a traffic campaign's and its ad
// group's optimization_goal in place of the fixed CLICKS. This file adds the deployment gate and
// the raw-key check, and turns a refusal into the synchronous 400 shape ("invalid campaign config:
// redditConfig.trafficGoal: ...").

// redditTrafficGoalKey is redditConfig's traffic-goal field.
const redditTrafficGoalKey = "trafficGoal"

// redditTrafficGoalEnabled reports whether this deployment opted in. Read per call, like
// redditAttributionWindowEnabled, so it flips without a rebuild.
func redditTrafficGoalEnabled() bool {
	return os.Getenv(constants.EnvRedditTrafficGoalEnabled) == "true"
}

// checkRedditTrafficGoal applies every trafficGoal rule, shared by PreflightCreate and Dispatch, the
// way checkRedditAttributionWindow does: the RAW redditConfig decides presence and type (only the
// exact key, a non-blank string), a present field then needs the deployment gate, and its value
// must be an accepted one and suit the objective (reddit.ResolveTrafficGoal). LANDING_PAGE_VISIT is
// refused whatever the gate. An absent field
// is never refused, whatever the gate; null and "" are.
func checkRedditTrafficGoal(config json.RawMessage, cfg redditConfig) error {
	raw, present, err := redditConfigField(config, redditTrafficGoalKey)
	if err != nil || !present {
		return err
	}
	invalid := func(format string, args ...any) error {
		return domain.WrapPreflightRefusal(fmt.Errorf("%w: redditConfig.%s: %s", domain.ErrCreateConfigInvalid, redditTrafficGoalKey, fmt.Sprintf(format, args...)))
	}
	var goal string
	if isJSONNull(raw) || json.Unmarshal(raw, &goal) != nil {
		return invalid("must be a string, one of %s; omit it for the default, CLICKS", strings.Join(reddit.TrafficGoals(), ", "))
	}
	if strings.TrimSpace(goal) == "" {
		return invalid("an empty value is refused; omit the field for the default, CLICKS")
	}
	// Before the gate: turning the flag on would not help (#1175).
	if err := reddit.CheckTrafficGoalRefused(goal); err != nil {
		return invalid("%s", err.Error())
	}
	if !redditTrafficGoalEnabled() {
		env := constants.EnvRedditTrafficGoalEnabled
		return invalid("disabled on this deployment (%s is not \"true\"); omit %s, or ask an operator to set %s to \"true\"", env, redditTrafficGoalKey, env)
	}
	if _, err := reddit.ResolveTrafficGoal(cfg.Objective, goal); err != nil {
		return invalid("%s", err.Error())
	}
	return nil
}
