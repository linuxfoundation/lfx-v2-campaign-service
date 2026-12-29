// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"os"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// checkMetaMinROAS refuses a metaConfig.minRoas (#1187) while META_VALUE_BIDDING_ENABLED is not exactly
// "true", and otherwise one meta.CheckMinROAS refuses. Nil is no minimum. The VALUE goal it needs is
// checkMetaCreativeOptions', behind the same flag.
func checkMetaMinROAS(goal string, minROAS *float64) error {
	if minROAS == nil {
		return nil
	}
	if os.Getenv(constants.EnvMetaValueBiddingEnabled) != "true" {
		return metaCreativeOptionDisabled("minRoas", constants.EnvMetaValueBiddingEnabled)
	}
	_, err := meta.CheckMinROAS(minROAS, goal)
	return err
}
