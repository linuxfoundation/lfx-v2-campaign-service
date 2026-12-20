// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// The lead generation objective (#946): redditConfig.objective "lead_generation", sent as Reddit's
// LEAD_GENERATION objective as an offsite lead campaign (no lead form: Reddit retired form create).
// This file adds the deployment gate. The objective itself is resolved by the client like every
// other (redditObjectiveParams).

// redditLeadGenerationObjective is the redditConfig.objective value this gate governs.
const redditLeadGenerationObjective = "lead_generation"

// redditLeadGenerationEnabled reports whether this deployment opted in. Read per call, like the
// other Reddit gates, so it flips without a rebuild.
func redditLeadGenerationEnabled() bool {
	return os.Getenv(constants.EnvRedditLeadGenerationEnabled) == "true"
}

// checkRedditLeadGeneration refuses objective "lead_generation" while the deployment gate is off,
// as the synchronous 400 shape ("invalid campaign config: redditConfig.objective: ..."). Shared by
// PreflightCreate and Dispatch. It reads BOTH the raw redditConfig key, like
// checkRedditConversionEvent, so a decode that failed on another field still sees the objective,
// and the decoded cfg.Objective, which is what the client sends: a duplicated key such as
// "objective":"lead_generation","objective":null leaves the raw lookup on the final null while the
// decode keeps the string, and must not pass the gate. Any other objective, or none, is left to
// the client.
func checkRedditLeadGeneration(config json.RawMessage, cfg redditConfig) error {
	raw, present, err := redditConfigField(config, "objective")
	if err != nil {
		return err
	}
	requested := cfg.Objective == redditLeadGenerationObjective
	if present && !requested {
		var objective string
		requested = json.Unmarshal(raw, &objective) == nil && objective == redditLeadGenerationObjective
	}
	if !requested || redditLeadGenerationEnabled() {
		return nil
	}
	env := constants.EnvRedditLeadGenerationEnabled
	return domain.WrapPreflightRefusal(fmt.Errorf("%w: redditConfig.objective: \"lead_generation\" is disabled on this deployment (%s is not \"true\"); use another objective, or ask an operator to set %s to \"true\"",
		domain.ErrCreateConfigInvalid, env, env))
}
