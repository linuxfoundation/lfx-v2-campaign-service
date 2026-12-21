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
// ErrPreflightNotApplicable. Only the gated keys are decoded, so an unrelated wrong-typed field
// cannot let a gated input through; a config that does not decode is otherwise left to
// Dispatch. Dispatch keeps the same gates as a backstop.
func (d *GoogleAdsDispatcher) PreflightCreate(_ context.Context, _ string, _ model.Provider, config json.RawMessage) error {
	// Only the gated keys, each as raw JSON: a full googleAdsConfig decode stops at the first
	// field it cannot take (a demandGenAdGroups marketingImages entry of the wrong type), which
	// would leave a gated list after it unread and let it through to a 202 (#967 review).
	var gated struct {
		DemandGenChannels     json.RawMessage `json:"demandGenChannels"`
		ExcludedContentLabels json.RawMessage `json:"excludedContentLabels"`
	}
	_ = unmarshalPlatformConfig(config, "googleAdsConfig", &gated)
	// G14: any demandGenChannels list at all, `[]` included and on any channel; null is absent,
	// as Dispatch reads it.
	if len(gated.DemandGenChannels) > 0 && !isJSONNull(gated.DemandGenChannels) && !googleAdsDemandGenChannelsEnabled() {
		return googleAdsCreateConfigDisabled("demandGenChannels is",
			constants.EnvGoogleAdsDemandGenChannelsEnabled, "demandGenChannels")
	}
	// G15: any non-empty excludedContentLabels list, whatever its entries hold and on any
	// channel. A value that is not a list is left to Dispatch's decode.
	var labels []json.RawMessage
	if json.Unmarshal(gated.ExcludedContentLabels, &labels) == nil && len(labels) > 0 &&
		!googleAdsContentSuitabilityEnabled() {
		return googleAdsCreateConfigDisabled("excludedContentLabels is",
			constants.EnvGoogleAdsContentSuitabilityEnabled, "excludedContentLabels")
	}
	return domain.ErrPreflightNotApplicable
}
