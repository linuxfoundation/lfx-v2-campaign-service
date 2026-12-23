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

// LinkedInCampaignArchiver is an OPTIONAL dispatcher capability (cs#1040, LinkedIn only): set a
// campaign this service created to ARCHIVED. Every guard runs BEFORE the write, the write is sent
// at most once, a nil error carries APPLIED or ALREADY_IN_STATE, and an unknown outcome is an error
// implementing Unconfirmed() bool.
type LinkedInCampaignArchiver interface {
	ArchiveLinkedInCampaign(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign) (*model.LinkedInCampaignArchiveResult, error)
}

// SupportsLinkedInArchive reports whether platform's dispatcher implements LinkedInCampaignArchiver.
func (o *Orchestrator) SupportsLinkedInArchive(platform model.Provider) bool {
	d, ok := o.dispatchers[platform]
	if !ok {
		return false
	}
	_, ok = d.(LinkedInCampaignArchiver)
	return ok
}

// ArchiveLinkedInCampaign archives one campaign through the dispatcher's LinkedInCampaignArchiver,
// under the campaign toggle's total deadline.
func (o *Orchestrator) ArchiveLinkedInCampaign(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign) (*model.LinkedInCampaignArchiveResult, error) {
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", domain.ErrLinkedInArchiveUnsupported, platform)
	}
	archiver, ok := d.(LinkedInCampaignArchiver)
	if !ok {
		return nil, fmt.Errorf("%w: %s", domain.ErrLinkedInArchiveUnsupported, platform)
	}
	if campaign == nil || strings.TrimSpace(campaign.PlatformCampaignID) == "" {
		return nil, ErrCampaignNotProvisioned
	}
	callCtx, cancel := context.WithTimeout(ctx, toggleCallTimeout)
	defer cancel()
	start := time.Now()
	res, aerr := archiver.ArchiveLinkedInCampaign(callCtx, projectID, platform, campaign)
	o.recordUpstream(ctx, platform, opArchiveLinkedInCampaign, start, aerr)
	if aerr != nil {
		return nil, aerr
	}
	if res == nil {
		return nil, fmt.Errorf("%s campaign archiver returned a nil result with no error", platform)
	}
	return res, nil
}

// linkedInCampaignArchiveEnabled reports whether this deployment opted in to archiving LinkedIn
// campaigns (cs#1040). Read per call; only the exact value "true" enables it.
func linkedInCampaignArchiveEnabled() bool {
	return os.Getenv(constants.EnvLinkedInAdsCampaignArchiveEnabled) == "true"
}

// archiveNow is the clock the archive record is stamped with; a test may replace it.
var archiveNow = func() time.Time { return time.Now().UTC() }

// ArchiveLinkedinCampaign sets ONE LinkedIn campaign to ARCHIVED (cs#1040, LinkedIn brief item
// LC4), with the campaign levers' flag gate, If-Match, claim and cooldown. On APPLIED, or on
// ALREADY_IN_STATE with no record yet, the row's Result records linkedInArchivedAt; the row's own
// status is left alone (it is the run-state column, and archiving is LinkedIn's lifecycle).
func (s *BriefService) ArchiveLinkedinCampaign(ctx context.Context, p *briefs.ArchiveLinkedinCampaignPayload) (*briefs.LinkedinCampaignArchive, error) {
	if !linkedInCampaignArchiveEnabled() {
		return nil, &briefs.BadRequestError{Code: "400", Message: fmt.Sprintf("archiving a campaign is disabled on this deployment (%s is not \"true\"); archive it in LinkedIn Campaign Manager, or ask an operator to enable it", constants.EnvLinkedInAdsCampaignArchiveEnabled)}
	}
	_, campaignRepo, _, orch, err := s.ready()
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
	if !orch.SupportsLinkedInArchive(existing.Platform) {
		return nil, &briefs.BadRequestError{Code: "400", Message: "archiving a campaign is supported for LinkedIn campaigns only"}
	}
	if !model.CampaignStatusToggleable(existing.Status) {
		return nil, &briefs.ConflictError{Code: "409", Message: "campaign is not in a state where it can be archived (it is still provisioning or needs reconciliation); resolve its status first"}
	}
	if strings.TrimSpace(existing.PlatformCampaignID) == "" {
		return nil, &briefs.ConflictError{Code: "409", Message: "campaign is not fully provisioned — it has no platform campaign id yet, so there is nothing to archive"}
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
	logFields := []any{"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", p.CampaignID, "platform", existing.Platform}

	res, aerr := orch.ArchiveLinkedInCampaign(ctx, p.ProjectID, existing.Platform, existing)
	if aerr != nil {
		var unconfirmed interface{ Unconfirmed() bool }
		if errors.As(aerr, &unconfirmed) && unconfirmed.Unconfirmed() {
			slog.WarnContext(ctx, "linkedin campaign archive is UNCONFIRMED (the platform may or may not reflect it)", append(logFields, "error", safeErrSummary(aerr))...)
			releaseNow = false
			campaignRepo.ReleaseCampaignLockAfterCooldown(lockToken, unconfirmedLockCooldown)
			return nil, &briefs.ConnServiceUnavailableError{Code: "503", Message: "archiving the campaign on LinkedIn is UNCONFIRMED — it may or may not be archived; check it in Campaign Manager before retrying (a retry finds it archived and sends nothing)"}
		}
		return nil, s.classifyLinkedInArchiveError(ctx, p.ProjectID, p.BriefID, p.CampaignID, existing.Platform, aerr, logFields)
	}
	switch res.Outcome {
	case model.MetaAdSetApplied, model.MetaAdSetAlreadyInState:
	default:
		slog.ErrorContext(ctx, "linkedin campaign archive returned an unrecognised outcome; reporting it as UNCONFIRMED", logFields...)
		releaseNow = false
		campaignRepo.ReleaseCampaignLockAfterCooldown(lockToken, unconfirmedLockCooldown)
		return nil, &briefs.ConnServiceUnavailableError{Code: "503", Message: "archiving the campaign on LinkedIn is UNCONFIRMED; check it in Campaign Manager before retrying"}
	}

	curVersion := version
	archivedAt := model.LinkedInArchivedAt(existing.Result)
	if res.Outcome == model.MetaAdSetApplied || archivedAt == "" {
		now := archiveNow()
		updated, rerr := model.WithLinkedInArchivedAt(existing.Result, now)
		if rerr != nil {
			slog.ErrorContext(ctx, "linkedin campaign archived but its record could not be built", append(logFields, "error", rerr)...)
			return nil, &briefs.ConnServiceUnavailableError{Code: "503", Message: "the campaign IS archived on LinkedIn, but recording that on the campaign failed; do not retry the archive — read the campaign for a fresh ETag"}
		}
		row := *existing
		row.Result = updated
		row.UpdatedBy = attributedActor(ctx, "archive linkedin campaign")
		pctx, cancel := persistCtxFor(ctx)
		saved, uerr := campaignRepo.ReplaceCampaign(pctx, &row, version, lockToken, s.campaignIndexPayload(indexer.ActionUpdated))
		cancel()
		if uerr != nil {
			slog.ErrorContext(ctx, "linkedin campaign archived on the platform but recording it on the campaign row failed (platform/DB diverged)", append(logFields, "error", uerr)...)
			if errors.Is(uerr, domain.ErrPreconditionFailed) || errors.Is(uerr, domain.ErrNotFound) {
				return nil, &briefs.ConflictError{Code: "409", Message: "the campaign IS archived on LinkedIn, but this campaign was modified or deleted by another request meanwhile, so the archive was not recorded; repeat the call with a fresh ETag to record it (LinkedIn is not written again)"}
			}
			return nil, &briefs.ConnServiceUnavailableError{Code: "503", Message: "the campaign IS archived on LinkedIn, but recording that on the campaign failed (or is unknown); read the campaign for a fresh ETag and repeat the call to record it (LinkedIn is not written again)"}
		}
		curVersion, archivedAt = saved.Version, now.Format(time.RFC3339)
	} else if _, verr := campaignRepo.VerifyClaimedVersion(ctx, p.ProjectID, p.BriefID, p.CampaignID, version, lockToken); verr != nil {
		slog.ErrorContext(ctx, "linkedin campaign already archived, but the campaign row could not be verified at the claimed version", append(logFields, "error", verr)...)
		if errors.Is(verr, domain.ErrPreconditionFailed) || errors.Is(verr, domain.ErrNotFound) {
			return nil, &briefs.ConflictError{Code: "409", Message: "the campaign is archived on LinkedIn, but this campaign was modified meanwhile; read it for a fresh ETag"}
		}
		return nil, &briefs.ConnServiceUnavailableError{Code: "503", Message: "the campaign is archived on LinkedIn, but verifying the campaign failed; read it for a fresh ETag and repeat the call (LinkedIn is not written again)"}
	}
	slog.InfoContext(ctx, "linkedin campaign archived", append(logFields, "outcome", res.Outcome, "previous_status", res.PreviousStatus)...)
	return &briefs.LinkedinCampaignArchive{
		CampaignID:     p.CampaignID,
		PreviousStatus: optionalString(res.PreviousStatus),
		Outcome:        res.Outcome,
		ArchivedAt:     archivedAt,
		Etag:           optStr(briefETag(curVersion)),
	}, nil
}

// classifyLinkedInArchiveError maps an archive failure that wrote nothing. Its own sentinels come
// first; the rest are the creative lever's connection classes (classifyLinkedInCreativeError),
// whose generic 503 and 500 are reworded. Upstream text is logged, never returned.
func (s *BriefService) classifyLinkedInArchiveError(ctx context.Context, projectID, briefID, campaignID string, platform model.Provider, aerr error, logFields []any) error {
	const nothing = " — nothing was changed"
	switch {
	case errors.Is(aerr, domain.ErrLinkedInArchiveUnsupported):
		return &briefs.BadRequestError{Code: "400", Message: "archiving a campaign is supported for LinkedIn campaigns only"}
	case errors.Is(aerr, domain.ErrLinkedInArchiveActive):
		return &briefs.ConflictError{Code: "409", Message: "LinkedIn reports the campaign ACTIVE; pause it first (toggle-campaign-status PAUSED), then archive it" + nothing}
	case errors.Is(aerr, domain.ErrLinkedInArchiveUnwritable):
		slog.WarnContext(ctx, "linkedin campaign archive refused", append(logFields, "error", safeErrSummary(aerr))...)
		return &briefs.ConflictError{Code: "409", Message: "this campaign cannot be archived here: it was adopted (archive it in Campaign Manager), or LinkedIn reports it cancelled, removed or with no status" + nothing}
	case errors.Is(aerr, domain.ErrLinkedInArchiveRefused):
		slog.WarnContext(ctx, "linkedin refused the campaign archive", append(logFields, "error", safeErrSummary(aerr))...)
		return &briefs.ConflictError{Code: "409", Message: "LinkedIn refused to archive the campaign; check it in Campaign Manager" + nothing}
	case errors.Is(aerr, domain.ErrPlatformCampaignAbsent):
		return &briefs.ConflictError{Code: "409", Message: "LinkedIn reports no such campaign under the connection's ad account" + nothing}
	case errors.Is(aerr, domain.ErrStoredPlatformIDInvalid):
		return &briefs.ConflictError{Code: "409", Message: "the campaign's stored LinkedIn campaign id is not valid, so it cannot be archived from here; archive it in Campaign Manager" + nothing}
	case errors.Is(aerr, ErrCampaignNotProvisioned):
		return &briefs.ConflictError{Code: "409", Message: "campaign is not fully provisioned, so there is nothing to archive" + nothing}
	case errors.Is(aerr, domain.ErrConnectionAbsent):
		return &briefs.NotFoundError{Code: "404", Message: "this project has no LinkedIn connection; connect LinkedIn before archiving its campaigns"}
	}
	mapped := s.classifyLinkedInCreativeError(ctx, linkedInCreativeLeverNoun, projectID, briefID, campaignID, platform, aerr)
	var unav *briefs.ConnServiceUnavailableError
	if errors.As(mapped, &unav) {
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: "the campaign could not be archived; nothing was changed on LinkedIn"}
	}
	var internal *briefs.InternalServerError
	if errors.As(mapped, &internal) {
		return &briefs.InternalServerError{Code: "500", Message: "the campaign could not be archived; nothing was changed on LinkedIn"}
	}
	return mapped
}
