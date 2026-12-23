// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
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

// LinkedInCreativeAdder is an OPTIONAL dispatcher capability (cs#1035, LinkedIn only): add ONE
// creative to a campaign this service created. Every guard (the campaign's format and ownership,
// the inputs, a replaced creative's ownership) runs BEFORE the first write. A nil error carries the
// confirmed creative. A failure at or after the first write is a *model.LinkedInCreativeAddWriteError
// naming what exists; any other error means nothing was written.
type LinkedInCreativeAdder interface {
	AddLinkedInCreative(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, brief *model.CampaignBrief, add model.LinkedInCreativeAdd) (*model.LinkedInCreativeAddResult, error)
}

// SupportsLinkedInCreativeAdd reports whether platform's dispatcher implements LinkedInCreativeAdder.
func (o *Orchestrator) SupportsLinkedInCreativeAdd(platform model.Provider) bool {
	d, ok := o.dispatchers[platform]
	if !ok {
		return false
	}
	_, ok = d.(LinkedInCreativeAdder)
	return ok
}

// AddLinkedInCreative adds one creative through the dispatcher's LinkedInCreativeAdder, under the
// creativeAddCallTimeout deadline.
func (o *Orchestrator) AddLinkedInCreative(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, brief *model.CampaignBrief, add model.LinkedInCreativeAdd) (*model.LinkedInCreativeAddResult, error) {
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", domain.ErrLinkedInCreativeAddUnsupported, platform)
	}
	adder, ok := d.(LinkedInCreativeAdder)
	if !ok {
		return nil, fmt.Errorf("%w: %s", domain.ErrLinkedInCreativeAddUnsupported, platform)
	}
	if campaign == nil || strings.TrimSpace(campaign.PlatformCampaignID) == "" {
		return nil, ErrCampaignNotProvisioned
	}
	callCtx, cancel := context.WithTimeout(ctx, creativeAddCallTimeout)
	defer cancel()
	start := time.Now()
	res, aerr := adder.AddLinkedInCreative(callCtx, projectID, platform, campaign, brief, add)
	o.recordUpstream(ctx, platform, opAddLinkedInCreative, start, aerr)
	if aerr != nil {
		return nil, aerr
	}
	if res == nil {
		return nil, fmt.Errorf("%s creative adder returned a nil result with no error", platform)
	}
	return res, nil
}

// creativeAddCallTimeout bounds the SYNCHRONOUS add on the request goroutine: reads, the uploads (a
// video and its thumbnail, #1059) and the processing wait (the dispatcher's linkedInAddImageWait / linkedInAddVideoWait), then up to
// three single-send writes. Stated as a relationship, like toggleCallTimeout: a replace then runs
// the creative status lever under toggleCallTimeout, and the two together must stay under
// constants.DefaultWriteTimeout so the caller still receives the answer.
const creativeAddCallTimeout = 65 * time.Second

// linkedInCreativeAddEnabled reports whether this deployment opted in to adding LinkedIn creatives
// (cs#1035). Read per call; only the exact value "true" enables it.
func linkedInCreativeAddEnabled() bool {
	return os.Getenv(constants.EnvLinkedInAdsCreativeAddEnabled) == "true"
}

// AddLinkedinCreative adds ONE creative to a LinkedIn campaign (cs#1035, LinkedIn brief item LC2),
// with the per-creative lever's flag gate, If-Match, claim and cooldown. Adding records nothing on
// the row. A REPLACE then pauses the old creative through ToggleLinkedinCreativeStatus itself (LC1),
// after the claim is released and only once the new creative is confirmed ACTIVE, so the pause is
// recorded on the row by exactly the machinery a direct pause uses and the campaign never holds no
// active creative.
func (s *BriefService) AddLinkedinCreative(ctx context.Context, p *briefs.AddLinkedinCreativePayload) (*briefs.LinkedinCreativeAdd, error) {
	if !linkedInCreativeAddEnabled() {
		return nil, &briefs.BadRequestError{Code: "400", Message: fmt.Sprintf("adding a creative is disabled on this deployment (%s is not \"true\"); add it in LinkedIn Campaign Manager, or ask an operator to enable it", constants.EnvLinkedInAdsCreativeAddEnabled)}
	}
	replaces := strings.TrimSpace(derefString(p.ReplacesCreativeID))
	if replaces != "" {
		if !p.Activate {
			return nil, &briefs.BadRequestError{Code: "400", Message: "replaces_creative_id needs activate true: the old creative is paused only once the new one is ACTIVE, so the campaign is never left with no active creative"}
		}
		if !linkedInCreativeStatusEnabled() {
			return nil, &briefs.BadRequestError{Code: "400", Message: fmt.Sprintf("replacing a creative pauses the old one, and per-creative status changes are disabled on this deployment (%s is not \"true\"); add the creative without replaces_creative_id", constants.EnvLinkedInAdsCreativeStatusEnabled)}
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
	if !orch.SupportsLinkedInCreativeAdd(existing.Platform) {
		return nil, &briefs.BadRequestError{Code: "400", Message: "adding a creative is supported for LinkedIn campaigns only"}
	}
	if !model.CampaignStatusToggleable(existing.Status) {
		return nil, &briefs.ConflictError{Code: "409", Message: "campaign is not in a state where creatives can be added (it is still provisioning or needs reconciliation); resolve its status first"}
	}
	if strings.TrimSpace(existing.PlatformCampaignID) == "" {
		return nil, &briefs.ConflictError{Code: "409", Message: "campaign is not fully provisioned — it has no platform campaign id yet, so a creative cannot be added"}
	}
	brief, berr := briefRepo.GetBrief(ctx, p.ProjectID, p.BriefID)
	if berr != nil {
		return nil, mapBriefErr(berr)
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
	logFields := []any{"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", p.CampaignID,
		"platform", existing.Platform, "activate", p.Activate, "replaces_creative_id", replaces,
		"image_asset", derefString(p.ImageAssetID) != "", "video_asset", derefString(p.VideoAssetID) != "",
		"thumbnail_asset", derefString(p.ThumbnailAssetID) != "", "captions_asset", derefString(p.CaptionsAssetID) != ""}

	add := model.LinkedInCreativeAdd{
		IntroText:          p.IntroText,
		Headline:           p.Headline,
		Description:        derefString(p.Description),
		CallToAction:       derefString(p.CallToAction),
		Name:               derefString(p.Name),
		ImageAssetID:       derefString(p.ImageAssetID),
		VideoAssetID:       derefString(p.VideoAssetID),
		ThumbnailAssetID:   derefString(p.ThumbnailAssetID),
		CaptionsAssetID:    derefString(p.CaptionsAssetID),
		Activate:           p.Activate,
		ReplacesCreativeID: replaces,
	}
	res, aerr := orch.AddLinkedInCreative(ctx, p.ProjectID, existing.Platform, existing, brief, add)
	if aerr != nil {
		var we *model.LinkedInCreativeAddWriteError
		if errors.As(aerr, &we) {
			return nil, linkedInCreativeAddWriteErr(ctx, we, campaignRepo, lockToken, &releaseNow, logFields)
		}
		return nil, s.classifyLinkedInCreativeAddError(ctx, p.ProjectID, p.BriefID, p.CampaignID, existing.Platform, aerr, logFields)
	}
	added := "the new creative " + res.CreativeID + " WAS added on LinkedIn (" + strings.ToLower(res.IntendedStatus) + ")"
	if _, verr := campaignRepo.VerifyClaimedVersion(ctx, p.ProjectID, p.BriefID, p.CampaignID, version, lockToken); verr != nil {
		slog.ErrorContext(ctx, "linkedin creative added on the platform but the campaign row could not be verified at the claimed version",
			append(logFields, "creative_id", res.CreativeID, "error", verr)...)
		if errors.Is(verr, domain.ErrPreconditionFailed) || errors.Is(verr, domain.ErrNotFound) {
			return nil, &briefs.ConflictError{Code: "409", Message: added + ", but this campaign was modified or deleted by another request meanwhile; do not repeat this call (it adds another creative) — read the campaign for a fresh ETag"}
		}
		return nil, &briefs.ConnServiceUnavailableError{Code: "503", Message: added + ", but verifying the campaign row failed; do not repeat this call (it adds another creative) — read the campaign for a fresh ETag"}
	}
	slog.InfoContext(ctx, "linkedin creative added on the ad platform",
		append(logFields, "creative_id", res.CreativeID, "post_urn", res.PostURN, "intended_status", res.IntendedStatus)...)
	out := &briefs.LinkedinCreativeAdd{
		CampaignID:     p.CampaignID,
		CreativeID:     res.CreativeID,
		PostUrn:        res.PostURN,
		IntendedStatus: res.IntendedStatus,
		Etag:           optStr(briefETag(version)),
	}
	if replaces == "" {
		return out, nil
	}
	// The pause of the old creative is LC1's lever, run as its own request at the version this
	// call claimed and verified, once this call's claim is released.
	releaseNow = false
	_ = campaignRepo.ReleaseCampaignLock(ctx, lockToken)
	etag := briefETag(version)
	change, terr := s.ToggleLinkedinCreativeStatus(ctx, &briefs.ToggleLinkedinCreativeStatusPayload{
		BearerToken: p.BearerToken,
		ProjectID:   p.ProjectID,
		BriefID:     p.BriefID,
		CampaignID:  p.CampaignID,
		CreativeID:  replaces,
		IfMatch:     &etag,
		Status:      model.MetaAdSetStatusPaused,
	})
	if terr != nil {
		slog.WarnContext(ctx, "linkedin creative added and activated, but pausing the creative it replaces failed",
			append(logFields, "creative_id", res.CreativeID, "error", terr)...)
		return nil, linkedInReplacePauseErr(added, replaces, terr)
	}
	out.ReplacedCreativeID = &replaces
	out.ReplacedOutcome = &change.Outcome
	out.DeliberatelyPaused = &change.DeliberatelyPaused
	out.Etag = change.Etag
	return out, nil
}

// linkedInReplacePauseErr answers a replace whose new creative is ACTIVE but whose old one was not
// confirmed paused: the pause's own status code, its message prefixed with what was added.
func linkedInReplacePauseErr(added, replaced string, terr error) error {
	return replacePauseErr(added+" and is ACTIVE, but pausing creative "+replaced+" did not complete: ",
		" — pause it through the creative status endpoint; do not repeat this call (it adds another creative)", terr)
}

// replacePauseErr is terr, the status lever's error for the pause of a replaced creative or ad, with
// its message between head and tail. A 412 becomes a 409: the caller's own ETag was current.
func replacePauseErr(head, tail string, terr error) error {
	var (
		bad   *briefs.BadRequestError
		conf  *briefs.ConflictError
		pre   *briefs.PreconditionFailedError
		unav  *briefs.ConnServiceUnavailableError
		inner *briefs.InternalServerError
	)
	switch {
	case errors.As(terr, &bad):
		return &briefs.BadRequestError{Code: bad.Code, Message: head + bad.Message + tail}
	case errors.As(terr, &conf):
		return &briefs.ConflictError{Code: conf.Code, Message: head + conf.Message + tail}
	case errors.As(terr, &pre):
		return &briefs.ConflictError{Code: "409", Message: head + "the campaign was modified by another request meanwhile" + tail}
	case errors.As(terr, &unav):
		return &briefs.ConnServiceUnavailableError{Code: unav.Code, Message: head + unav.Message + tail}
	case errors.As(terr, &inner):
		return &briefs.InternalServerError{Code: inner.Code, Message: head + inner.Message + tail}
	}
	return &briefs.ConnServiceUnavailableError{Code: "503", Message: head + "the pause failed" + tail}
}

// linkedInCreativeAddWriteErr answers an add that failed at or after its first write: it names what
// exists and never reports success. An outcome that may have committed holds the claim for the
// cooldown, as every unconfirmed lever does.
func linkedInCreativeAddWriteErr(ctx context.Context, we *model.LinkedInCreativeAddWriteError, campaignRepo domain.CampaignRepository, lockToken domain.CampaignLockToken, releaseNow *bool, logFields []any) error {
	fields := append(logFields, "post_urn", we.PostURN, "creative_id", we.CreativeID,
		"creative_unconfirmed", we.CreativeUnconfirmed, "activate_unconfirmed", we.ActivateUnconfirmed, "error", safeErrSummary(we))
	hold := func() {
		*releaseNow = false
		campaignRepo.ReleaseCampaignLockAfterCooldown(lockToken, unconfirmedLockCooldown)
	}
	const noRetry = " (a retry adds another creative)"
	switch {
	case we.CreativeID != "" && we.ActivateUnconfirmed:
		slog.WarnContext(ctx, "linkedin creative added, but its activation is UNCONFIRMED", fields...)
		hold()
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: "the new creative " + we.CreativeID + " was added as a draft, but whether it is now ACTIVE is UNCONFIRMED; check it in Campaign Manager, then set its status through the creative status endpoint" + noRetry + "; no other creative was changed"}
	case we.CreativeID != "":
		slog.WarnContext(ctx, "linkedin creative added, but LinkedIn refused its activation", fields...)
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: "the new creative " + we.CreativeID + " was added but is still a DRAFT: LinkedIn refused to activate it; activate it through the creative status endpoint" + noRetry + "; no other creative was changed"}
	case we.PostURN != "" && we.CreativeUnconfirmed:
		slog.WarnContext(ctx, "linkedin creative add is UNCONFIRMED after its dark post was created", fields...)
		hold()
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: "the dark post " + we.PostURN + " was created, but whether its creative was created is UNCONFIRMED — a DRAFT creative may exist under the campaign; check Campaign Manager before retrying" + noRetry}
	case we.PostURN != "":
		slog.WarnContext(ctx, "linkedin refused the new creative after its dark post was created", fields...)
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: "the dark post " + we.PostURN + " was created, but LinkedIn refused the creative, so nothing was added to the campaign; the dark post serves nothing"}
	default:
		slog.WarnContext(ctx, "linkedin creative add: creating the dark post is UNCONFIRMED", fields...)
		hold()
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: "creating the new creative's dark post is UNCONFIRMED — a dark post may exist, attached to no creative; nothing was added to the campaign" + noRetry}
	}
}

// classifyLinkedInCreativeAddError maps a failure of the add that wrote nothing. Its own sentinels
// come first; the rest are the creative lever's (classifyLinkedInCreativeError), whose generic 503
// is reworded for an add. Upstream text is logged, never returned; an input or format refusal
// returns its operator-safe PreflightRefusal message.
func (s *BriefService) classifyLinkedInCreativeAddError(ctx context.Context, projectID, briefID, campaignID string, platform model.Provider, aerr error, logFields []any) error {
	const nothing = " — nothing was added"
	refusal := func(fallback string) string {
		var r *domain.PreflightRefusal
		if errors.As(aerr, &r) {
			return r.OperatorMessage() + nothing
		}
		return fallback + nothing
	}
	switch {
	case errors.Is(aerr, domain.ErrLinkedInCreativeAddUnsupported):
		return &briefs.BadRequestError{Code: "400", Message: "adding a creative is supported for LinkedIn campaigns only"}
	case errors.Is(aerr, domain.ErrLinkedInCreativeAddInvalid):
		return &briefs.BadRequestError{Code: "400", Message: refusal("the new creative is not valid")}
	case errors.Is(aerr, domain.ErrLinkedInCreativeAddUnfit):
		slog.WarnContext(ctx, "linkedin creative add refused: the campaign cannot take it", append(logFields, "error", safeErrSummary(aerr))...)
		return &briefs.ConflictError{Code: "409", Message: refusal("this campaign cannot take a new creative here")}
	case errors.Is(aerr, domain.ErrLinkedInCreativeAddNoTime):
		slog.WarnContext(ctx, "linkedin creative add refused: the media took too long to process", append(logFields, "error", safeErrSummary(aerr))...)
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: "LinkedIn took too long to process the new creative's image or video, so nothing was created; retry in a few minutes"}
	case errors.Is(aerr, domain.ErrLinkedInCreativeNotInCampaign):
		return &briefs.ConflictError{Code: "409", Message: "LinkedIn does not report the creative to replace under this campaign" + nothing}
	case errors.Is(aerr, domain.ErrLinkedInCreativeUnwritable):
		return &briefs.ConflictError{Code: "409", Message: "the creative to replace is archived, cancelled or removed on LinkedIn" + nothing}
	case errors.Is(aerr, domain.ErrLinkedInCreativeAdopted):
		return &briefs.ConflictError{Code: "409", Message: "this campaign was adopted, so its creatives are added in LinkedIn Campaign Manager" + nothing}
	case errors.Is(aerr, domain.ErrConnectionNotUsable) && errors.As(aerr, new(*domain.PreflightRefusal)):
		return &briefs.ConflictError{Code: "409", Message: refusal("this project's LinkedIn connection is not usable")}
	case errors.Is(aerr, domain.ErrPlatformCampaignAbsent):
		return &briefs.ConflictError{Code: "409", Message: "LinkedIn reports no such campaign under the connection's ad account" + nothing}
	}
	noun := linkedInCreativeLeverNoun
	noun.op = opAddLinkedInCreative
	mapped := s.classifyLinkedInCreativeError(ctx, noun, projectID, briefID, campaignID, platform, aerr)
	var unav *briefs.ConnServiceUnavailableError
	if errors.As(mapped, &unav) {
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: "the creative could not be added; nothing was created on LinkedIn"}
	}
	var internal *briefs.InternalServerError
	if errors.As(mapped, &internal) {
		return &briefs.InternalServerError{Code: "500", Message: "the creative could not be added; nothing was created on LinkedIn"}
	}
	return mapped
}
