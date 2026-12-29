// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// MetaAdAdder is an OPTIONAL dispatcher capability (#1105, Meta only): add ONE ad to the ad set this
// service created for a campaign. Every guard (the campaign's and the ad set's ownership and state,
// the inputs, a replaced ad's ownership) runs BEFORE the first write. A nil error carries the
// confirmed ad. A failure at or after the first write is a *model.MetaAdAddWriteError naming what
// exists; any other error means nothing was written.
type MetaAdAdder interface {
	AddMetaAd(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, brief *model.CampaignBrief, add model.MetaAdAdd) (*model.MetaAdAddResult, error)
}

// SupportsMetaAdAdd reports whether platform's dispatcher implements MetaAdAdder.
func (o *Orchestrator) SupportsMetaAdAdd(platform model.Provider) bool {
	d, ok := o.dispatchers[platform]
	if !ok {
		return false
	}
	_, ok = d.(MetaAdAdder)
	return ok
}

// AddMetaAd adds one ad through the dispatcher's MetaAdAdder, under creativeAddCallTimeout: the reads,
// the media upload and a video's processing wait, then up to three single-send writes.
func (o *Orchestrator) AddMetaAd(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, brief *model.CampaignBrief, add model.MetaAdAdd) (*model.MetaAdAddResult, error) {
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", domain.ErrMetaAdAddUnsupported, platform)
	}
	adder, ok := d.(MetaAdAdder)
	if !ok {
		return nil, fmt.Errorf("%w: %s", domain.ErrMetaAdAddUnsupported, platform)
	}
	if campaign == nil || strings.TrimSpace(campaign.PlatformCampaignID) == "" {
		return nil, ErrCampaignNotProvisioned
	}
	callCtx, cancel := context.WithTimeout(ctx, creativeAddCallTimeout)
	defer cancel()
	start := time.Now()
	res, aerr := adder.AddMetaAd(callCtx, projectID, platform, campaign, brief, add)
	o.recordUpstream(ctx, platform, opAddMetaAd, start, aerr)
	if aerr != nil {
		return nil, aerr
	}
	if res == nil {
		return nil, fmt.Errorf("%s ad adder returned a nil result with no error", platform)
	}
	return res, nil
}

// metaAdAddEnabled reports whether this deployment opted in to adding Meta ads (#1105). Read per
// call; only the exact value "true" enables it.
func metaAdAddEnabled() bool {
	return os.Getenv(constants.EnvMetaAdAddEnabled) == "true"
}

// AddMetaAd adds ONE ad to a Meta campaign's recorded ad set (#1105), with the per-ad lever's flag
// gate, If-Match, claim and cooldown. Adding records nothing on the row. A REPLACE then pauses the
// old ad through ToggleMetaAdStatus itself, after the claim is released and only once the new ad is
// confirmed ACTIVE, so the pause is recorded on the row by the machinery a direct pause uses.
func (s *BriefService) AddMetaAd(ctx context.Context, p *briefs.AddMetaAdPayload) (*briefs.MetaAdAdd, error) {
	if !metaAdAddEnabled() {
		return nil, &briefs.BadRequestError{Code: "400", Message: fmt.Sprintf("adding an ad is disabled on this deployment (%s is not \"true\"); add it in Meta Ads Manager, or ask an operator to enable it", constants.EnvMetaAdAddEnabled)}
	}
	if p.AdSetID != nil && !metaAdSetIDOK(*p.AdSetID) {
		return nil, &briefs.BadRequestError{Code: "400", Message: metaAdSetIDShape}
	}
	replaces := derefString(p.ReplacesAdID)
	if p.ReplacesAdID != nil {
		if !metaAdSetIDOK(replaces) {
			return nil, &briefs.BadRequestError{Code: "400", Message: "replaces_ad_id must be a Meta ad id: 1-32 digits without a leading zero"}
		}
		if !p.Activate {
			return nil, &briefs.BadRequestError{Code: "400", Message: "replaces_ad_id needs activate true: the old ad is paused only once the new one is ACTIVE"}
		}
		if !metaAdPauseEnabled() {
			return nil, &briefs.BadRequestError{Code: "400", Message: fmt.Sprintf("replacing an ad pauses the old one, and per-ad status changes are disabled on this deployment (%s is not \"true\"); add the ad without replaces_ad_id", constants.EnvMetaAdPauseEnabled)}
		}
	}
	briefRepo, campaignRepo, _, orch, err := s.ready()
	if err != nil {
		return nil, err
	}
	version, err := parseBriefIfMatch(p.IfMatch)
	if err != nil {
		return nil, err
	}
	existing, gerr := campaignRepo.GetCampaign(ctx, p.ProjectID, p.BriefID, p.CampaignID)
	if gerr != nil {
		return nil, mapBriefErr(gerr)
	}
	if existing.Version != version {
		return nil, &briefs.PreconditionFailedError{Code: "412", Message: "the supplied ETag does not match the current version"}
	}
	if !orch.SupportsMetaAdAdd(existing.Platform) {
		return nil, &briefs.BadRequestError{Code: "400", Message: "adding an ad is supported for Meta campaigns only"}
	}
	if !model.CampaignStatusToggleable(existing.Status) {
		return nil, &briefs.ConflictError{Code: "409", Message: "campaign is not in a state where ads can be added (it is still provisioning or needs reconciliation); resolve its status first"}
	}
	if strings.TrimSpace(existing.PlatformCampaignID) == "" {
		return nil, &briefs.ConflictError{Code: "409", Message: "campaign is not fully provisioned — it has no platform campaign id yet, so an ad cannot be added"}
	}
	brief, berr := briefRepo.GetBrief(ctx, p.ProjectID, p.BriefID)
	if berr != nil {
		return nil, mapBriefErr(berr)
	}
	// Same gate as create: the brief supplies the new ad's landing page, and an edit withdraws its approval.
	if brief.Status != model.BriefApproved {
		return nil, &briefs.BadRequestError{Code: "400", Message: "brief must be approved before adding an ad"}
	}

	if err := s.requireMetaAdAddPartnerRole(ctx, p.ProjectID, existing); err != nil {
		return nil, err
	}

	_, lockToken, cerr := campaignRepo.ClaimCampaignVersion(ctx, p.ProjectID, p.BriefID, p.CampaignID, version)
	if cerr != nil {
		return nil, mapBriefErr(cerr)
	}
	releaseNow := true
	defer func() {
		if releaseNow {
			_ = campaignRepo.ReleaseCampaignLock(ctx, lockToken)
		}
	}()
	// Again under the claim and on its connection, at the version read above (409 when an edit
	// withdrew it meanwhile).
	if cerr := campaignRepo.ConfirmBriefApprovedUnderClaim(ctx, p.ProjectID, p.BriefID, brief.Version, lockToken); cerr != nil {
		return nil, mapBriefErr(cerr)
	}
	logFields := []any{"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", p.CampaignID,
		"platform", existing.Platform, "activate", p.Activate, "replaces_ad_id", replaces, "ad_set_id", derefString(p.AdSetID),
		"image_asset", derefString(p.ImageAssetID) != "", "video_asset", derefString(p.VideoAssetID) != ""}

	res, aerr := orch.AddMetaAd(ctx, p.ProjectID, existing.Platform, existing, brief, model.MetaAdAdd{
		AdSetID:      derefString(p.AdSetID),
		PrimaryText:  p.PrimaryText,
		Headline:     p.Headline,
		Description:  derefString(p.Description),
		ImageAssetID: derefString(p.ImageAssetID),
		VideoAssetID: derefString(p.VideoAssetID),
		Activate:     p.Activate,
		ReplacesAdID: replaces,
	})
	if aerr != nil {
		var we *model.MetaAdAddWriteError
		if errors.As(aerr, &we) {
			if we.Unconfirmed {
				releaseNow = false
				campaignRepo.ReleaseCampaignLockAfterCooldown(lockToken, unconfirmedLockCooldown)
			}
			slog.WarnContext(ctx, "meta ad add failed after its first write", append(logFields, "stage", we.Stage, "unconfirmed", we.Unconfirmed,
				"video_id", we.VideoID, "creative_id", we.CreativeID, "ad_id", we.AdID, "error", safeErrSummary(we))...)
			return nil, metaAdAddWriteErr(we)
		}
		return nil, s.classifyMetaAdAddError(ctx, p.ProjectID, p.BriefID, p.CampaignID, existing.Platform, aerr, logFields)
	}
	added := "the new ad " + res.AdID + " WAS added on Meta (" + strings.ToLower(res.Status) + ")"
	if _, verr := campaignRepo.VerifyClaimedVersion(ctx, p.ProjectID, p.BriefID, p.CampaignID, version, lockToken); verr != nil {
		slog.ErrorContext(ctx, "meta ad added on the platform but the campaign row could not be verified at the claimed version",
			append(logFields, "ad_id", res.AdID, "error", verr)...)
		tail := "; do not repeat this call (it adds another ad) — read the campaign for a fresh ETag"
		if replaces != "" {
			tail = "; ad " + replaces + " was not paused" + tail
		}
		if errors.Is(verr, domain.ErrPreconditionFailed) || errors.Is(verr, domain.ErrNotFound) {
			return nil, &briefs.ConflictError{Code: "409", Message: added + ", but this campaign was modified or deleted by another request meanwhile" + tail}
		}
		return nil, &briefs.ConnServiceUnavailableError{Code: "503", Message: added + ", but verifying the campaign row failed" + tail}
	}
	slog.InfoContext(ctx, "meta ad added on the ad platform",
		append(logFields, "ad_id", res.AdID, "creative_id", res.CreativeID, "video_id", res.VideoID, "status", res.Status)...)
	etag := briefETag(version)
	out := &briefs.MetaAdAdd{
		CampaignID: p.CampaignID,
		AdSetID:    res.AdSetID,
		AdID:       res.AdID,
		CreativeID: res.CreativeID,
		VideoID:    optionalString(res.VideoID),
		Status:     res.Status,
		Etag:       optStr(etag),
	}
	if replaces == "" {
		return out, nil
	}
	// The pause of the old ad is the per-ad lever, run as its own request at the version this call
	// claimed and verified, once this call's claim is released.
	releaseNow = false
	_ = campaignRepo.ReleaseCampaignLock(ctx, lockToken)
	change, terr := s.ToggleMetaAdStatus(ctx, &briefs.ToggleMetaAdStatusPayload{
		BearerToken: p.BearerToken,
		ProjectID:   p.ProjectID,
		BriefID:     p.BriefID,
		CampaignID:  p.CampaignID,
		AdSetID:     res.AdSetID,
		AdID:        replaces,
		IfMatch:     &etag,
		Status:      model.MetaAdSetStatusPaused,
	})
	if terr != nil {
		slog.WarnContext(ctx, "meta ad added and activated, but pausing the ad it replaces failed",
			append(logFields, "ad_id", res.AdID, "error", terr)...)
		return nil, replacePauseErr("the new ad "+res.AdID+" WAS added on Meta and is ACTIVE, but pausing ad "+replaces+" did not complete: ",
			" — pause it through the ad status endpoint; do not repeat this call (it adds another ad)", terr)
	}
	out.ReplacedAdID = &replaces
	out.ReplacedOutcome = &change.Outcome
	out.Etag = change.Etag
	return out, nil
}

// requireMetaAdAddPartnerRole asks for the create's global_marketing_ops when the campaign's ads name a
// partner (#1224): the new ad puts the caller's own copy under that partner's name. The partner is read
// from the create's result, which the caller cannot edit; the dispatcher refuses a config snapshot naming
// another, and a result it cannot read.
func (s *BriefService) requireMetaAdAddPartnerRole(ctx context.Context, projectID string, campaign *model.Campaign) error {
	var result struct{ PartnerPageID, PartnerInstagramUserID string }
	if err := json.Unmarshal(campaign.Result, &result); err != nil || result.PartnerPageID+result.PartnerInstagramUserID == "" {
		return nil
	}
	return s.requireGlobalMarketingOps(ctx, projectID, "an ad on a meta partner campaign",
		&briefs.ConnServiceUnavailableError{Code: "503", Message: "could not verify the global_marketing_ops role that adding an ad to a campaign whose ads name a partner requires; nothing was created, retry"},
		&briefs.ForbiddenError{Code: "403", Message: "this campaign's ads name a partner, so adding one requires the global_marketing_ops role on this project"})
}

// metaAdAddWriteErr answers an add that failed at or after its first write, naming what exists.
func metaAdAddWriteErr(we *model.MetaAdAddWriteError) error {
	media := ""
	switch {
	case we.VideoID != "" && we.ImageUploaded:
		media = "; the uploaded video " + we.VideoID + " and its thumbnail are in the ad account's library"
	case we.VideoID != "":
		media = "; the uploaded video " + we.VideoID + " is in the ad account's library"
	case we.ImageUploaded:
		media = "; the uploaded image is in the ad account's library"
	}
	const (
		again     = "; a retry adds another ad"
		unchanged = "; no other ad was changed"
	)
	msg := ""
	switch we.Stage {
	case model.MetaAdAddActivate:
		if we.Unconfirmed {
			msg = "the new ad " + we.AdID + " (creative " + we.CreativeID + ") was added PAUSED, but whether it is now ACTIVE is UNCONFIRMED; check it in Meta Ads Manager, then set its status through the ad status endpoint" + again + unchanged
			break
		}
		msg = "the new ad " + we.AdID + " (creative " + we.CreativeID + ") was added but is still PAUSED: activating it failed; activate it through the ad status endpoint" + again + unchanged
	case model.MetaAdAddAd:
		creative := "the new ad's creative"
		if we.CreativeID != "" {
			creative = "the creative " + we.CreativeID
		}
		if we.Unconfirmed {
			msg = creative + " was created, but whether its ad was created is UNCONFIRMED: a PAUSED ad may exist in the ad set; check Meta Ads Manager before retrying" + media + unchanged
			break
		}
		msg = creative + " was created, but its ad was not, so nothing was added to the ad set; the creative serves nothing" + media
	case model.MetaAdAddCreative:
		if we.Unconfirmed {
			msg = "whether the new ad's creative was created is UNCONFIRMED: one may exist, attached to no ad; no ad was created" + media
			break
		}
		msg = "the new ad's creative was not created, so no ad was created" + media
	default:
		msg = "the new ad's image or video could not be prepared, so no creative or ad was created"
		if we.Unconfirmed {
			msg += "; whether its upload reached the ad account's library is UNCONFIRMED"
		}
		msg += media
	}
	return &briefs.ConnServiceUnavailableError{Code: "503", Message: msg}
}

// classifyMetaAdAddError maps a failure of the add that wrote nothing. Its own sentinels come first;
// the rest are the ad-set levers' (classifyMetaAdSetError). Upstream text is logged, never returned;
// a refusal returns its operator-safe PreflightRefusal message.
func (s *BriefService) classifyMetaAdAddError(ctx context.Context, projectID, briefID, campaignID string, platform model.Provider, aerr error, logFields []any) error {
	const nothing = " — nothing was added"
	refusal := func(fallback string) string {
		var r *domain.PreflightRefusal
		if errors.As(aerr, &r) {
			return r.OperatorMessage() + nothing
		}
		return fallback + nothing
	}
	switch {
	case errors.Is(aerr, domain.ErrMetaAdAddUnsupported):
		return &briefs.BadRequestError{Code: "400", Message: "adding an ad is supported for Meta campaigns only"}
	case errors.Is(aerr, domain.ErrMetaAdAddInvalid):
		return &briefs.BadRequestError{Code: "400", Message: refusal("the new ad is not valid")}
	case errors.Is(aerr, domain.ErrMetaAdInvalid):
		return &briefs.BadRequestError{Code: "400", Message: "replaces_ad_id must be a Meta ad id: 1-32 digits without a leading zero"}
	case errors.Is(aerr, domain.ErrMetaAdAddUnfit):
		slog.WarnContext(ctx, "meta ad add refused: the campaign cannot take it", append(logFields, "error", safeErrSummary(aerr))...)
		return &briefs.ConflictError{Code: "409", Message: refusal("this campaign cannot take a new ad here")}
	case errors.Is(aerr, domain.ErrMetaAdAddNoTime):
		slog.WarnContext(ctx, "meta ad add refused: too little time was left", append(logFields, "error", safeErrSummary(aerr))...)
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: "reading the campaign and loading the new ad's media took too long, so nothing was created; retry in a few minutes"}
	case errors.Is(aerr, domain.ErrMetaAdAddBusy):
		slog.WarnContext(ctx, "meta ad add refused: no asset memory was available", append(logFields, "error", safeErrSummary(aerr))...)
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: "this service is busy with other images and videos, so nothing was created; retry in a few minutes"}
	case errors.Is(aerr, domain.ErrMetaAdNotInAdSet):
		slog.WarnContext(ctx, "meta ad add refused: the ad to replace is not this campaign's", append(logFields, "error", safeErrSummary(aerr))...)
		return &briefs.ConflictError{Code: "409", Message: "Meta does not report the ad to replace under this campaign's ad set and the connected ad account" + nothing}
	case errors.Is(aerr, domain.ErrMetaAdUnwritable):
		return &briefs.ConflictError{Code: "409", Message: "the ad to replace is deleted or archived on Meta" + nothing}
	}
	return s.classifyMetaAdSetError(ctx, "add_ad", projectID, briefID, campaignID, platform, aerr)
}
