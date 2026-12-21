// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// googleAdsCreateConfigDisabled is the synchronous (HTTP 400) form of googleAdsInputDisabled:
// the same sentence, wrapped in domain.ErrCreateConfigInvalid so the create endpoint refuses
// before any job exists. Subject, env and fields are fixed strings, never caller values.
func googleAdsCreateConfigDisabled(subject, env, fields string) error {
	return domain.WrapPreflightRefusal(fmt.Errorf(
		"%w: google-ads: %s disabled on this deployment (%s is not \"true\"); omit %s; "+
			"or ask an operator to set %s to \"true\"",
		domain.ErrCreateConfigInvalid, subject, env, fields, env))
}

// PreflightCreate implements service.CreatePreflighter: it refuses, before the create job
// exists, a googleAdsConfig that sets an input its deployment gate keeps off, so the caller
// gets a 400 instead of a 202 and a failed job. It never calls Google; every other outcome is
// ErrPreflightNotApplicable. The decode is best-effort (as MetaDispatcher.PreflightCreate's):
// an unrelated wrong-typed field must not let a gated input through, and a config that does
// not decode is otherwise left to Dispatch. Dispatch keeps the same gates as a backstop.
func (d *GoogleAdsDispatcher) PreflightCreate(_ context.Context, _ string, _ model.Provider, config json.RawMessage) error {
	var cfg googleAdsConfig
	_ = unmarshalPlatformConfig(config, "googleAdsConfig", &cfg)
	// G14: any demandGenChannels list at all, `[]` included and on any channel.
	if cfg.DemandGenChannels != nil && !googleAdsDemandGenChannelsEnabled() {
		return googleAdsCreateConfigDisabled("demandGenChannels is",
			constants.EnvGoogleAdsDemandGenChannelsEnabled, "demandGenChannels")
	}
	return domain.ErrPreflightNotApplicable
}
