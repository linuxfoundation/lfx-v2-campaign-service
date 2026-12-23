// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"fmt"
	"os"
	"time"

	conn "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_connections"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// LinkedInCampaignGroupReader is an OPTIONAL dispatcher capability: list the campaign groups on the
// ad account a LinkedIn create for the project uses (#1066). Type-asserted like
// LinkedInLeadFormReader.
//
// A successful call MUST return a result with a NON-NIL Groups slice. called reports whether
// LinkedIn was actually contacted.
type LinkedInCampaignGroupReader interface {
	ListLinkedInCampaignGroups(ctx context.Context, projectID string, platform model.Provider) (res *model.LinkedInCampaignGroups, called bool, err error)
}

const opListLinkedInCampaignGroups = "list_linkedin_campaign_groups"

// linkedInCampaignGroupsCallTimeout bounds the campaign group read: up to ten sequential pages.
const linkedInCampaignGroupsCallTimeout = 30 * time.Second

// ReadLinkedInCampaignGroups lists the campaign groups on the ad account a LinkedIn create for the
// project uses, through the platform's dispatcher. A pure read; nothing is persisted.
func (o *Orchestrator) ReadLinkedInCampaignGroups(ctx context.Context, projectID string, platform model.Provider) (*model.LinkedInCampaignGroups, error) {
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", ErrTargetingLookupUnsupported, platform)
	}
	r, ok := d.(LinkedInCampaignGroupReader)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrTargetingLookupUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, linkedInCampaignGroupsCallTimeout)
	defer cancel()
	start := time.Now()
	res, called, err := r.ListLinkedInCampaignGroups(callCtx, projectID, platform)
	// Recorded only when LinkedIn was reached: a local refusal sent nothing.
	if called {
		o.recordUpstream(ctx, platform, opListLinkedInCampaignGroups, start, err)
	}
	if err != nil {
		return nil, err
	}
	if res == nil || res.Groups == nil {
		return nil, fmt.Errorf("%s campaign group reader returned a nil result with no error", platform)
	}
	return res, nil
}

var linkedInAdsCampaignGroupLookup = accountDiscovery{
	provider:    model.ProviderLinkedInAds,
	displayName: "linkedin ads",
	notUsableRemedy: "check that it is active, that the stored credential is valid json " +
		"with access_token set, and that an account_id is selected",
	operation: "campaign group lookup",
}

// ListLinkedinAdsCampaignGroups lists the campaign groups on the LinkedIn ad account a create for
// this project uses, for the linkedInConfig.campaignGroupId picker (#1066).
//
// Gated on global_marketing_ops at the gateway (the marketing-ops-api rule), like the other
// LinkedIn pickers: the LF system account is the fallback of every project without its own
// LinkedIn connection, so the answer can name other foundations' groups. Off unless
// LINKEDIN_ADS_CAMPAIGN_GROUP_SELECTION_ENABLED is "true" (400, before any credential is
// resolved), the flag that gates linkedInConfig.campaignGroupId itself. The reserved LF scope
// stays unaddressable.
func (s *ConnectionService) ListLinkedinAdsCampaignGroups(ctx context.Context, p *conn.ListLinkedinAdsCampaignGroupsPayload) (*conn.LinkedinAdsCampaignGroups, error) {
	if err := rejectSystemScope(p.ProjectID); err != nil {
		return nil, err
	}
	if os.Getenv(constants.EnvLinkedInAdsCampaignGroupSelectionEnabled) != "true" {
		return nil, &conn.BadRequestError{Code: "400", Message: "the linkedin campaign group read is disabled on this deployment (" +
			constants.EnvLinkedInAdsCampaignGroupSelectionEnabled + " is not \"true\"); ask an operator to enable it"}
	}
	_, _, orch, err := s.resolveBackendWithOrch(linkedInAdsCampaignGroupLookup.label())
	if err != nil {
		return nil, err
	}
	res, rerr := orch.ReadLinkedInCampaignGroups(linkedInPickerContext(ctx, p.AccountID), p.ProjectID, model.ProviderLinkedInAds)
	if rerr != nil {
		return nil, s.classifyTargetingLookupError(ctx, p.ProjectID, linkedInAdsCampaignGroupLookup, rerr)
	}
	out := make([]*conn.LinkedinAdsCampaignGroup, 0, len(res.Groups))
	for _, g := range res.Groups {
		out = append(out, &conn.LinkedinAdsCampaignGroup{
			ID: g.ID, Urn: g.URN, Name: g.Name, Status: g.Status,
			Start: epochMsRFC3339(g.StartMs), End: epochMsRFC3339(g.EndMs),
		})
	}
	return &conn.LinkedinAdsCampaignGroups{AccountID: res.AccountID, CampaignGroups: out, CampaignGroupCount: len(out)}, nil
}

// epochMsRFC3339 renders epoch milliseconds as an RFC 3339 UTC time, nil for nil.
func epochMsRFC3339(ms *int64) *string {
	if ms == nil {
		return nil
	}
	v := time.UnixMilli(*ms).UTC().Format(time.RFC3339)
	return &v
}
