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
// PreflightCreate and Dispatch. It reads the RAW redditConfig, like checkRedditConversionEvent, so
// a decode that failed on another field still sees the objective; any other objective, or none, is
// left to the client.
func checkRedditLeadGeneration(config json.RawMessage) error {
	raw, present, err := redditConfigField(config, "objective")
	if err != nil || !present {
		return err
	}
	var objective string
	if json.Unmarshal(raw, &objective) != nil || objective != redditLeadGenerationObjective {
		return nil
	}
	if !redditLeadGenerationEnabled() {
		env := constants.EnvRedditLeadGenerationEnabled
		return domain.WrapPreflightRefusal(fmt.Errorf("%w: redditConfig.objective: \"lead_generation\" is disabled on this deployment (%s is not \"true\"); use another objective, or ask an operator to set %s to \"true\"",
			domain.ErrCreateConfigInvalid, env, env))
	}
	return nil
}
