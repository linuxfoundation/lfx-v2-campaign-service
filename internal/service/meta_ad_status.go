// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// MetaAdStatusToggler is an OPTIONAL dispatcher capability (#550, gap 14, Meta only): pause or
// resume ONE ad of one ad set of a campaign. Its contract is MetaAdSetStatusToggler's: every guard
// (provenance, the ad's ownership by ad_set_id and the campaign, the adopted and unrecorded
// ACTIVATE refusals) runs BEFORE the write, the write is sent at most once, a nil error carries
// APPLIED or ALREADY_IN_STATE, an unknown outcome is an error implementing Unconfirmed() bool, and
// beforeWrite runs at most once, right before the write, never on ALREADY_IN_STATE.
type MetaAdStatusToggler interface {
	ToggleMetaAdStatus(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, adSetID, adID, status string, beforeWrite MetaAdSetBeforeWrite) (*model.MetaAdStatusResult, error)
}

// SupportsMetaAdToggle reports whether platform's dispatcher implements MetaAdStatusToggler.
func (o *Orchestrator) SupportsMetaAdToggle(platform model.Provider) bool {
	d, ok := o.dispatchers[platform]
	if !ok {
		return false
	}
	_, ok = d.(MetaAdStatusToggler)
	return ok
}

// ToggleMetaAdStatus pauses or resumes one ad through the dispatcher's MetaAdStatusToggler, under
// the campaign toggle's total deadline.
func (o *Orchestrator) ToggleMetaAdStatus(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, adSetID, adID, status string, beforeWrite MetaAdSetBeforeWrite) (*model.MetaAdStatusResult, error) {
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", domain.ErrMetaAdSetsUnsupported, platform)
	}
	toggler, ok := d.(MetaAdStatusToggler)
	if !ok {
		return nil, fmt.Errorf("%w: %s", domain.ErrMetaAdSetsUnsupported, platform)
	}
	if campaign == nil || strings.TrimSpace(campaign.PlatformCampaignID) == "" {
		return nil, ErrCampaignNotProvisioned
	}
	callCtx, cancel := context.WithTimeout(ctx, toggleCallTimeout)
	defer cancel()
	start := time.Now()
	res, terr := toggler.ToggleMetaAdStatus(callCtx, projectID, platform, campaign, adSetID, adID, status, beforeWrite)
	o.recordUpstream(ctx, platform, opToggleMetaAdStatus, start, terr)
	if terr != nil {
		return nil, terr
	}
	if res == nil {
		return nil, fmt.Errorf("%s ad toggler returned a nil result with no error", platform)
	}
	return res, nil
}

// metaAdPauseEnabled reports whether this deployment opted in to toggle-meta-ad-status (#550).
// Read per call; only the exact value "true" enables it.
func metaAdPauseEnabled() bool {
	return os.Getenv(constants.EnvMetaAdPauseEnabled) == "true"
}

// ToggleMetaAdStatus pauses or resumes ONE ad of one ad set of a Meta campaign (#550, gap 14).
//
// It is ToggleMetaAdSetStatus with the ad in place of the ad set (runPauseLever's contract, driven by
// adPauseRecord). The per-ad record lists ads of the campaign's RECORDED ad set (the only ones the
// campaign ACTIVATE cascade touches), so an ad of any other ad set, and anything on an ADOPTED row,
// records nothing.
func (s *BriefService) ToggleMetaAdStatus(ctx context.Context, p *briefs.ToggleMetaAdStatusPayload) (*briefs.MetaAdStatusChange, error) {
	if !metaAdPauseEnabled() {
		return nil, &briefs.BadRequestError{Code: "400", Message: fmt.Sprintf("per-ad status changes are disabled on this deployment (%s is not \"true\"); pause the campaign or its ad set instead, or ask an operator to enable it", constants.EnvMetaAdPauseEnabled)}
	}
	_, campaignRepo, _, orch, err := s.ready()
	if err != nil {
		return nil, err
	}
	version, err := parseBriefIfMatch(p.IfMatch)
	if err != nil {
		return nil, err
	}
	if p.Status != model.MetaAdSetStatusActive && p.Status != model.MetaAdSetStatusPaused {
		return nil, &briefs.BadRequestError{Code: "400", Message: "status must be 'ACTIVE' or 'PAUSED'"}
	}
	if !metaAdSetIDOK(p.AdSetID) {
		return nil, &briefs.BadRequestError{Code: "400", Message: "ad_set_id must be a Meta ad set id: 1-32 digits without a leading zero"}
	}
	if !metaAdSetIDOK(p.AdID) {
		return nil, &briefs.BadRequestError{Code: "400", Message: "ad_id must be a Meta ad id: 1-32 digits without a leading zero"}
	}
	existing, err := loadPauseLeverCampaign(ctx, campaignRepo, adLeverNoun, p.ProjectID, p.BriefID, p.CampaignID, version, p.Status,
		orch.SupportsMetaAdToggle, "ad status changes are supported for Meta campaigns only")
	if err != nil {
		return nil, err
	}
	var previous string
	row, outcome, err := s.runPauseLever(ctx, campaignRepo, pauseLever{
		noun: adLeverNoun, projectID: p.ProjectID, briefID: p.BriefID, campaignID: p.CampaignID, status: p.Status,
		entity: []any{"ad_set_id", p.AdSetID, "ad_id", p.AdID}, existing: existing, version: version,
		tracked: model.MetaAdSetRecorded(existing.Result, p.AdSetID),
		held:    model.MetaAdHeldPaused(existing.Result, p.AdID),
		setRec:  adPauseRecord(p.AdID, true), clearRec: adPauseRecord(p.AdID, false),
		toggle: func(beforeWrite MetaAdSetBeforeWrite) (string, error) {
			res, terr := orch.ToggleMetaAdStatus(ctx, p.ProjectID, existing.Platform, existing, p.AdSetID, p.AdID, p.Status, beforeWrite)
			if terr != nil {
				return "", terr
			}
			previous = res.PreviousStatus
			return res.Outcome, nil
		},
		classify: func(terr error) error {
			return s.classifyMetaAdSetError(ctx, "toggle_ad", p.ProjectID, p.BriefID, p.CampaignID, existing.Platform, terr)
		},
	})
	if err != nil {
		return nil, err
	}
	return &briefs.MetaAdStatusChange{
		CampaignID:      p.CampaignID,
		AdSetID:         p.AdSetID,
		AdID:            p.AdID,
		RequestedStatus: p.Status,
		Outcome:         outcome,
		PreviousStatus:  optionalString(previous),
		Etag:            optStr(briefETag(row.Version)),
	}, nil
}
