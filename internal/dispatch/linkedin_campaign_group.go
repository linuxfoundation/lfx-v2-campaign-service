// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/linkedin"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// Choosing an existing LinkedIn campaign group at create (#1066): linkedInConfig.campaignGroupId.
// The id rule lives once, in linkedin.NormalizeCampaignGroupID, and the group itself is read and
// checked inside CreateCampaign before anything is created; this file adds the deployment gate
// and the JSON-type check, turns a refusal into the synchronous 400 shape, and serves the picker.

// linkedinCampaignGroupSelectionEnabled reports whether this deployment opted in. Read per call,
// like the other LinkedIn gates, so it flips without a rebuild.
func linkedinCampaignGroupSelectionEnabled() bool {
	return os.Getenv(constants.EnvLinkedInAdsCampaignGroupSelectionEnabled) == "true"
}

// linkedinCampaignGroupID refuses a campaignGroupId while the deployment gate is off, and one
// linkedin.NormalizeCampaignGroupID refuses. "" (omitted, or null) is not a choice and is always
// accepted. Returns the bare id. Every refusal is a domain.ErrCreateConfigInvalid wrapped as a
// PreflightRefusal.
func linkedinCampaignGroupID(cfg linkedinConfig) (string, error) {
	if cfg.CampaignGroupID == "" {
		return "", nil
	}
	if !linkedinCampaignGroupSelectionEnabled() {
		env := constants.EnvLinkedInAdsCampaignGroupSelectionEnabled
		return "", domain.WrapPreflightRefusal(fmt.Errorf(
			"%w: linkedInConfig.%s disabled on this deployment (%s is not \"true\"); omit it, or ask an operator to set %s to \"true\"",
			domain.ErrCreateConfigInvalid, linkedin.FieldCampaignGroupID, env, env))
	}
	id, err := linkedin.NormalizeCampaignGroupID(cfg.CampaignGroupID)
	if err != nil {
		return "", domain.WrapPreflightRefusal(fmt.Errorf("%w: linkedInConfig.%w", domain.ErrCreateConfigInvalid, err))
	}
	return id, nil
}

// checkCampaignGroupIDShape refuses a campaignGroupId that is not a JSON string, so a wrong type
// (a bare number included) is the synchronous 400 rather than a value the best-effort pre-flight
// decode skips. null counts as absent. The key is matched case-insensitively, as encoding/json
// matches it.
func checkCampaignGroupIDShape(config json.RawMessage) error {
	var envelope map[string]json.RawMessage
	if json.Unmarshal(config, &envelope) != nil {
		return nil
	}
	var platformCfg map[string]json.RawMessage
	if json.Unmarshal(envelope["linkedInConfig"], &platformCfg) != nil {
		return nil
	}
	for k, raw := range platformCfg {
		if !strings.EqualFold(k, linkedin.FieldCampaignGroupID) || isJSONNull(raw) {
			continue
		}
		var s string
		if json.Unmarshal(raw, &s) != nil {
			return domain.WrapPreflightRefusal(fmt.Errorf("%w: linkedInConfig.%s: must be a string, the campaign group id or urn:li:sponsoredCampaignGroup:<id>",
				domain.ErrCreateConfigInvalid, linkedin.FieldCampaignGroupID))
		}
	}
	return nil
}

var _ service.LinkedInCampaignGroupReader = (*LinkedInDispatcher)(nil)

// ListLinkedInCampaignGroups lists the campaign groups on the ad account a LinkedIn create for the
// project uses (#1066), for the linkedInConfig.campaignGroupId picker. It resolves as the other
// picker reads do (createLookupClient, honouring the picker's account_id), so every group listed
// is on the account the create checks the chosen group against. Only ACTIVE, PAUSED and DRAFT
// groups are listed.
func (d *LinkedInDispatcher) ListLinkedInCampaignGroups(ctx context.Context, projectID string, platform model.Provider) (_ *model.LinkedInCampaignGroups, called bool, _ error) {
	res, client, accountID, err := d.createLookupClient(ctx, projectID, platform)
	if err != nil {
		return nil, false, err
	}
	groups, err := client.ListCampaignGroups(ctx)
	if err != nil {
		return nil, true, linkedInLookupError("list linkedin campaign groups", res, err)
	}
	out := make([]model.LinkedInCampaignGroup, 0, len(groups))
	for _, g := range groups {
		out = append(out, model.LinkedInCampaignGroup{ID: g.ID, URN: g.URN(), Name: g.Name, Status: g.Status, StartMs: g.StartMs, EndMs: g.EndMs})
	}
	return &model.LinkedInCampaignGroups{AccountID: accountID, Groups: out}, true, nil
}
