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
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/infrastructure/indexer"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// RedditAdCreativeChanger is an OPTIONAL dispatcher capability (cs#945, Reddit only): point ONE ad
// the create recorded for a campaign at a new promoted post. Its contract is
// RedditEntityStatusToggler's: every guard (the inputs, the id recorded on the row, provenance, the
// ad's ownership by the campaign and the connection's account) runs BEFORE the first write. A nil
// error carries the confirmed change. A failure at or after the post is authored is a
// *model.RedditAdCreativeWriteError naming what exists; any other error means nothing was written.
type RedditAdCreativeChanger interface {
	ChangeRedditAdCreative(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, adID string, change model.RedditAdCreativeChange) (*model.RedditAdCreativeResult, error)
}

// SupportsRedditAdCreative reports whether platform's dispatcher implements RedditAdCreativeChanger.
func (o *Orchestrator) SupportsRedditAdCreative(platform model.Provider) bool {
	d, ok := o.dispatchers[platform]
	if !ok {
		return false
	}
	_, ok = d.(RedditAdCreativeChanger)
	return ok
}

// ChangeRedditAdCreative changes one ad's creative through the dispatcher's RedditAdCreativeChanger,
// under the campaign toggle's total deadline.
func (o *Orchestrator) ChangeRedditAdCreative(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, adID string, change model.RedditAdCreativeChange) (*model.RedditAdCreativeResult, error) {
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", domain.ErrRedditAdCreativeUnsupported, platform)
	}
	changer, ok := d.(RedditAdCreativeChanger)
	if !ok {
		return nil, fmt.Errorf("%w: %s", domain.ErrRedditAdCreativeUnsupported, platform)
	}
	if campaign == nil || strings.TrimSpace(campaign.PlatformCampaignID) == "" {
		return nil, ErrCampaignNotProvisioned
	}
	callCtx, cancel := context.WithTimeout(ctx, toggleCallTimeout)
	defer cancel()
	start := time.Now()
	res, cerr := changer.ChangeRedditAdCreative(callCtx, projectID, platform, campaign, adID, change)
	o.recordUpstream(ctx, platform, opChangeRedditAdCreative, start, cerr)
	if cerr != nil {
		return nil, cerr
	}
	if res == nil {
		return nil, fmt.Errorf("%s ad creative changer returned a nil result with no error", platform)
	}
	return res, nil
}

// redditAdCreativeUpdateEnabled reports whether this deployment opted in to the Reddit ad creative
// lever (cs#945). Read per call; only the exact value "true" enables it.
func redditAdCreativeUpdateEnabled() bool {
	return os.Getenv(constants.EnvRedditAdCreativeUpdateEnabled) == "true"
}

// ChangeRedditAdCreative points ONE recorded ad of a Reddit campaign at a new promoted post
// (cs#945). It is toggleRedditEntityStatus's sibling — the same flag gate, If-Match, claim and
// cooldown — but records nothing new: the only row write is the ad's post in a one-ad-per-variant
// create's variantAds, kept in step with what the ad now shows.
func (s *BriefService) ChangeRedditAdCreative(ctx context.Context, p *briefs.ChangeRedditAdCreativePayload) (*briefs.RedditAdCreativeChange, error) {
	if !redditAdCreativeUpdateEnabled() {
		return nil, &briefs.BadRequestError{Code: "400", Message: fmt.Sprintf("ad creative changes are disabled on this deployment (%s is not \"true\"); change the ad in Reddit Ads Manager, or ask an operator to enable it", constants.EnvRedditAdCreativeUpdateEnabled)}
	}
	_, campaignRepo, _, orch, err := s.ready()
	if err != nil {
		return nil, err
	}
	version, err := parseBriefIfMatch(p.IfMatch)
	if err != nil {
		return nil, err
	}
	change := model.RedditAdCreativeChange{
		Headline:     p.Headline,
		CallToAction: derefString(p.CallToAction),
		ImageURL:     derefString(p.ImageURL),
		ImageAssetID: derefString(p.ImageAssetID),
		ClickURL:     derefString(p.ClickURL),
	}
	existing, gerr := campaignRepo.GetCampaign(ctx, p.ProjectID, p.BriefID, p.CampaignID)
	if gerr != nil {
		return nil, mapBriefErr(gerr)
	}
	if existing.Version != version {
		return nil, &briefs.PreconditionFailedError{Code: "412", Message: "the supplied ETag does not match the current version"}
	}
	if !orch.SupportsRedditAdCreative(existing.Platform) {
		return nil, &briefs.BadRequestError{Code: "400", Message: "ad creative changes are supported for Reddit campaigns only"}
	}
	if !model.CampaignStatusToggleable(existing.Status) && existing.Status != model.CampaignStatusCreatedDegraded {
		return nil, &briefs.ConflictError{Code: "409", Message: "campaign is not in a state where its ads can be changed (it is still provisioning or needs reconciliation); resolve its status first"}
	}
	if strings.TrimSpace(existing.PlatformCampaignID) == "" {
		return nil, &briefs.ConflictError{Code: "409", Message: "campaign is not fully provisioned — it has no platform campaign id yet, so it has no ads to change"}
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
		"platform", existing.Platform, "ad_id", p.AdID, "click_url_supplied", change.ClickURL != "",
		"image_asset", change.ImageAssetID != ""}

	res, terr := orch.ChangeRedditAdCreative(ctx, p.ProjectID, existing.Platform, existing, p.AdID, change)
	if terr != nil {
		var we *model.RedditAdCreativeWriteError
		if errors.As(terr, &we) {
			return nil, redditAdCreativeWriteErr(ctx, we, campaignRepo, lockToken, &releaseNow, logFields)
		}
		return nil, s.classifyRedditAdCreativeError(ctx, p.ProjectID, existing.Platform, terr, logFields)
	}

	curVersion := version
	updatedResult, recordChanged, rerr := model.WithRedditVariantAdPost(existing.Result, p.AdID, res.PostID)
	switch {
	case rerr != nil:
		slog.ErrorContext(ctx, "reddit ad creative changed on the platform but the campaign row's variant record could not be rebuilt",
			append(logFields, "post_id", res.PostID, "error", rerr)...)
		return nil, &briefs.ConnServiceUnavailableError{Code: "503", Message: "the ad's creative was changed on Reddit (it now shows post " + res.PostID + "), but the campaign's record of the ad's post could not be updated"}
	case recordChanged:
		row := *existing
		row.Result = updatedResult
		row.UpdatedBy = attributedActor(ctx, "change reddit ad creative")
		pctx, cancel := persistCtxFor(ctx)
		updated, uerr := campaignRepo.ReplaceCampaign(pctx, &row, version, lockToken, s.campaignIndexPayload(indexer.ActionUpdated))
		cancel()
		if uerr != nil {
			slog.ErrorContext(ctx, "reddit ad creative changed on the platform but recording the ad's new post on the campaign row failed (platform/DB diverged)",
				append(logFields, "post_id", res.PostID, "error", uerr)...)
			if errors.Is(uerr, domain.ErrPreconditionFailed) || errors.Is(uerr, domain.ErrNotFound) {
				return nil, &briefs.ConflictError{Code: "409", Message: "the ad's creative WAS changed on Reddit (it now shows post " + res.PostID + "), but this campaign was modified or deleted by another request meanwhile, so its record of the ad's post was not updated"}
			}
			if errors.Is(uerr, domain.ErrWriteOutcomeUnknown) {
				// The commit's acknowledgement was lost: PostgreSQL may have committed, so the row
				// may or may not record the new post, and its ETag may or may not have moved. Say
				// so rather than "not updated", and send the caller to re-read for a fresh ETag.
				return nil, &briefs.ConnServiceUnavailableError{Code: "503", Message: "the ad's creative WAS changed on Reddit (it now shows post " + res.PostID + "), but whether the campaign's record of the ad's post was updated is unknown (the database did not confirm the write), so the campaign's ETag may have changed; do not repeat this change — read the campaign for a fresh ETag before changing it again"}
			}
			return nil, &briefs.ConnServiceUnavailableError{Code: "503", Message: "the ad's creative WAS changed on Reddit (it now shows post " + res.PostID + "), but the campaign's record of the ad's post could not be updated"}
		}
		curVersion = updated.Version
	default:
		if _, verr := campaignRepo.VerifyClaimedVersion(ctx, p.ProjectID, p.BriefID, p.CampaignID, version, lockToken); verr != nil {
			slog.ErrorContext(ctx, "reddit ad creative changed on the platform but the campaign row could not be verified at the claimed version",
				append(logFields, "post_id", res.PostID, "error", verr)...)
			if errors.Is(verr, domain.ErrPreconditionFailed) || errors.Is(verr, domain.ErrNotFound) {
				return nil, &briefs.ConflictError{Code: "409", Message: "the ad's creative WAS changed on Reddit (it now shows post " + res.PostID + "), but this campaign was modified or deleted by another request meanwhile; read the campaign for a fresh ETag before changing it again"}
			}
			return nil, &briefs.ConnServiceUnavailableError{Code: "503", Message: "the ad's creative WAS changed on Reddit (it now shows post " + res.PostID + "), but verifying the campaign row failed; read the campaign for a fresh ETag before changing it again"}
		}
	}
	slog.InfoContext(ctx, "reddit ad creative changed on the ad platform",
		append(logFields, "post_id", res.PostID, "previous_post_id", res.PreviousPostID, "variant_record_updated", recordChanged)...)
	return &briefs.RedditAdCreativeChange{
		CampaignID:      p.CampaignID,
		AdID:            p.AdID,
		PostID:          res.PostID,
		PreviousPostID:  optionalString(res.PreviousPostID),
		ClickURLChanged: res.ClickURLChanged,
		Etag:            optStr(briefETag(curVersion)),
	}, nil
}

// derefString is *v, or "" for nil.
func derefString(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}

// redditAdCreativeWriteErr answers a creative change that failed at or after its first write: it
// names the new post when one exists and never reports success. A PATCH whose outcome is unknown
// holds the claim for the cooldown, as every unconfirmed lever does.
func redditAdCreativeWriteErr(ctx context.Context, we *model.RedditAdCreativeWriteError, campaignRepo domain.CampaignRepository, lockToken domain.CampaignLockToken, releaseNow *bool, logFields []any) error {
	fields := append(logFields, "post_id", we.PostID, "ad_unconfirmed", we.AdUnconfirmed, "error", safeErrSummary(we))
	switch {
	case we.PostID != "" && we.AdUnconfirmed:
		slog.WarnContext(ctx, "reddit ad creative change is UNCONFIRMED: the new post exists, and whether the ad points at it is unknown", fields...)
		*releaseNow = false
		campaignRepo.ReleaseCampaignLockAfterCooldown(lockToken, unconfirmedLockCooldown)
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: "the new promoted post " + we.PostID + " was created, but whether the ad now shows it is UNCONFIRMED — it may still show its old post; check the ad in Reddit Ads Manager before retrying (a retry creates another post)"}
	case we.PostID != "":
		slog.WarnContext(ctx, "reddit ad creative change failed after its new post was created: the ad still shows its old post", fields...)
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: "the new promoted post " + we.PostID + " was created, but Reddit refused to point the ad at it, so the ad STILL SHOWS ITS OLD POST; the new post is attached to no ad (a retry creates another post)"}
	default:
		slog.WarnContext(ctx, "reddit ad creative change: creating the new post is UNCONFIRMED; the ad was not changed", fields...)
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: "creating the new promoted post is UNCONFIRMED — a post may exist on the ad account's profile, attached to no ad; the ad was not changed (a retry creates another post)"}
	}
}

// classifyRedditAdCreativeError maps an orchestrator failure of the creative lever that wrote
// nothing onto this service's error set, as classifyRedditEntityError does for the status levers.
// Upstream text is logged (bounded), never returned; an input refusal returns its operator-safe
// PreflightRefusal message.
func (s *BriefService) classifyRedditAdCreativeError(ctx context.Context, projectID string, platform model.Provider, aerr error, logFields []any) error {
	const failed = "the ad's creative could not be changed; nothing was changed on Reddit"
	const nothing = " — nothing was changed"
	switch {
	case errors.Is(aerr, domain.ErrRedditAdCreativeUnsupported):
		return &briefs.BadRequestError{Code: "400", Message: "ad creative changes are supported for Reddit campaigns only"}
	case errors.Is(aerr, domain.ErrRedditEntityInvalid):
		return &briefs.BadRequestError{Code: "400", Message: "the ad id must be a Reddit id: 1-64 letters, digits or underscores"}
	case errors.Is(aerr, domain.ErrRedditAdCreativeInvalid):
		msg := "the new creative is not valid; nothing was sent"
		var refusal *domain.PreflightRefusal
		if errors.As(aerr, &refusal) {
			msg = refusal.OperatorMessage() + nothing
		}
		return &briefs.BadRequestError{Code: "400", Message: msg}
	case errors.Is(aerr, domain.ErrRedditEntityNotRecorded):
		return &briefs.ConflictError{Code: "409", Message: "only an ad this service created for the campaign can be changed here (an adopted campaign records none); change any other in Reddit Ads Manager" + nothing}
	case errors.Is(aerr, domain.ErrRedditEntityNotInCampaign):
		slog.WarnContext(ctx, "reddit ad creative change refused: Reddit does not report the ad under this campaign", append(logFields, "error", safeErrSummary(aerr))...)
		return &briefs.ConflictError{Code: "409", Message: "Reddit does not report the ad under this campaign as this service recorded it" + nothing}
	case errors.Is(aerr, domain.ErrRedditEntityUnwritable):
		return &briefs.ConflictError{Code: "409", Message: "the ad is archived or deleted on Reddit, so its creative cannot be changed" + nothing}
	case errors.Is(aerr, domain.ErrStoredPlatformIDInvalid):
		slog.WarnContext(ctx, "reddit ad creative change blocked: the campaign row's stored platform id is not a valid Reddit id", append(logFields, "error", safeErrSummary(aerr))...)
		return &briefs.ConflictError{Code: "409", Message: "the campaign's stored Reddit id is not valid, so its ads cannot be addressed" + nothing}
	case errors.Is(aerr, ErrCampaignNotProvisioned):
		return &briefs.ConflictError{Code: "409", Message: "campaign is not fully provisioned — it has no platform campaign id yet, so it has no ads to change"}
	case errors.Is(aerr, ErrCampaignAccountMismatch):
		slog.WarnContext(ctx, "reddit ad creative change blocked: the campaign or ad belongs to a different ad account than the current connection", append(logFields, "error", safeErrSummary(aerr))...)
		return &briefs.ConflictError{Code: "409", Message: "the campaign belongs to a different ad account than this project's current connection — reconnect the original account first" + nothing}
	case errors.Is(aerr, domain.ErrSystemConnectionNotUsable):
		slog.ErrorContext(ctx, "the LF system connection is not usable; reddit ad creative changes are failing for every project without its own connection",
			"project_id", projectID, "platform", platform, "reason", unusableConnectionReason(aerr))
		return &briefs.InternalServerError{Code: "500", Message: failed}
	case errors.Is(aerr, domain.ErrSystemConnectionMissing):
		slog.ErrorContext(ctx, "the LF system connection is not installed; reddit ad creative changes are failing while force-system mode is on",
			"project_id", projectID, "platform", platform)
		return &briefs.InternalServerError{Code: "500", Message: failed}
	case errors.Is(aerr, domain.ErrServiceDefect):
		slog.ErrorContext(ctx, "reddit ad creative change blocked by a defect in this service",
			"project_id", projectID, "platform", platform, "reason", unusableConnectionReason(aerr))
		return &briefs.InternalServerError{Code: "500", Message: failed}
	case errors.Is(aerr, domain.ErrCredentialDecryptionFailed):
		slog.ErrorContext(ctx, "stored credentials failed authenticated decryption; reddit ad creative change cannot proceed",
			"project_id", credentialOwnerProject(aerr, projectID), "requested_by_project_id", projectID, "platform", platform)
		return &briefs.InternalServerError{Code: "500", Message: failed}
	case errors.Is(aerr, domain.ErrAccountNotSelected):
		return &briefs.ConflictError{Code: "409", Message: "this project's Reddit connection has no ad account selected — save an ad account id on the connection first" + nothing}
	case errors.Is(aerr, domain.ErrConnectionAbsent):
		return &briefs.NotFoundError{Code: "404", Message: "this project has no connection for the campaign's ad platform; connect Reddit before changing its ads"}
	case errors.Is(aerr, domain.ErrConnectionNotUsable):
		slog.WarnContext(ctx, "connection is not usable for a reddit ad creative change",
			"project_id", projectID, "platform", platform, "reason", unusableConnectionReason(aerr))
		return &briefs.ConflictError{Code: "409", Message: "this project's Reddit connection is not usable — check that it is active, that its stored credential is complete, and that an ad account is selected" + nothing}
	default:
		slog.WarnContext(ctx, "reddit ad creative change failed upstream", append(logFields, "error", safeErrSummary(aerr))...)
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: failed}
	}
}
