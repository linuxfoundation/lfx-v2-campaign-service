// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"os"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// checkMetaCostCap refuses a metaConfig.costCap (#1038) while META_COST_CAP_ENABLED is not exactly
// "true", and otherwise one meta.CheckCostCap refuses. Nil is no cap. The minor-unit encoding needs
// the account currency, so the client checks it before its first write. costCap and adSchedule are
// passed apart from cfg because PreflightCreate decodes each on its own.
func checkMetaCostCap(cfg metaConfig, costCap *float64, adSchedule *meta.AdSchedule, manualBid bool) error {
	if costCap == nil {
		return nil
	}
	if os.Getenv(constants.EnvMetaCostCapEnabled) != "true" {
		return metaCreativeOptionDisabled("costCap", constants.EnvMetaCostCapEnabled)
	}
	return meta.CheckCostCap(costCap, cfg.Objective, manualBid, adSchedule != nil, cfg.Budget)
}
