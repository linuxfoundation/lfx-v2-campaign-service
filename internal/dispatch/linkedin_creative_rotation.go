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

// LinkedIn creative rotation at create time (#963): linkedInConfig.creativeSelection, sent as the
// campaign's creativeSelection. The value rule lives once, in linkedin.ValidateCreativeSelection;
// this file adds the deployment gate and the JSON-type check, and turns a refusal into the
// synchronous 400 shape ("invalid campaign config: linkedInConfig...").

// linkedinCreativeRotationEnabled reports whether this deployment opted in. Read per call, like
// linkedinDeliveryOptionsEnabled, so it flips without a rebuild.
func linkedinCreativeRotationEnabled() bool {
	return os.Getenv(constants.EnvLinkedInAdsCreativeRotationEnabled) == "true"
}

// linkedinCreativeSelection refuses a creativeSelection while the deployment gate is off, and a
// value linkedin.ValidateCreativeSelection refuses. "" (omitted, or null) is not a choice and is
// always accepted. Every refusal is a domain.ErrCreateConfigInvalid (a 400 from PreflightCreate)
// wrapped as a PreflightRefusal (a job that reached Dispatch copies it verbatim).
func linkedinCreativeSelection(cfg linkedinConfig) (string, error) {
	if cfg.CreativeSelection == "" {
		return "", nil
	}
	if !linkedinCreativeRotationEnabled() {
		env := constants.EnvLinkedInAdsCreativeRotationEnabled
		return "", domain.WrapPreflightRefusal(fmt.Errorf(
			"%w: linkedInConfig.%s disabled on this deployment (%s is not \"true\"); omit it, or ask an operator to set %s to \"true\"",
			domain.ErrCreateConfigInvalid, linkedin.FieldCreativeSelection, env, env))
	}
	if err := linkedin.ValidateCreativeSelection(cfg.CreativeSelection); err != nil {
		return "", domain.WrapPreflightRefusal(fmt.Errorf("%w: linkedInConfig: %w", domain.ErrCreateConfigInvalid, err))
	}
	return cfg.CreativeSelection, nil
}

// checkCreativeSelectionShape refuses a creativeSelection that is not a JSON string, so a wrong
// type is the synchronous 400 rather than a value the best-effort pre-flight decode skips (and
// the gate then never sees). null counts as absent, as encoding/json reads it. The key is matched
// case-insensitively, as encoding/json matches it.
func checkCreativeSelectionShape(config json.RawMessage) error {
	var envelope map[string]json.RawMessage
	if json.Unmarshal(config, &envelope) != nil {
		return nil
	}
	var platformCfg map[string]json.RawMessage
	if json.Unmarshal(envelope["linkedInConfig"], &platformCfg) != nil {
		return nil
	}
	for k, raw := range platformCfg {
		if !strings.EqualFold(k, linkedin.FieldCreativeSelection) || isJSONNull(raw) {
			continue
		}
		var s string
		if json.Unmarshal(raw, &s) != nil {
			return domain.WrapPreflightRefusal(fmt.Errorf("%w: linkedInConfig.%s: must be %q or %q",
				domain.ErrCreateConfigInvalid, linkedin.FieldCreativeSelection, linkedin.CreativeSelectionOptimized, linkedin.CreativeSelectionRoundRobin))
		}
	}
	return nil
}
