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

// RedditEntityStatusToggler is an OPTIONAL dispatcher capability (cs#900, Reddit only): pause or
// resume ONE ad group or ONE ad the create recorded for a campaign. Its contract is
// MetaAdStatusToggler's: every guard (the id recorded on the row, provenance, the entity's
// ownership by the campaign and the connection's account) runs BEFORE the write, the write is sent
// at most once, a nil error carries APPLIED or ALREADY_IN_STATE, an unknown outcome is an error
// implementing Unconfirmed() bool, and beforeWrite runs at most once, right before the write,
// never on ALREADY_IN_STATE. kind is model.RedditEntityAdGroup or model.RedditEntityAd. expected,
// when non-empty (#910), is the configured_status the caller last saw: when the pre-write read
// reports another, the toggler returns domain.ErrRedditEntityStatusChanged BEFORE beforeWrite and
// sends nothing; empty skips that check.
type RedditEntityStatusToggler interface {
	ToggleRedditEntityStatus(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, kind, id, status, expected string, beforeWrite MetaAdSetBeforeWrite) (*model.RedditEntityStatusResult, error)
}

// SupportsRedditEntityToggle reports whether platform's dispatcher implements
// RedditEntityStatusToggler.
func (o *Orchestrator) SupportsRedditEntityToggle(platform model.Provider) bool {
	d, ok := o.dispatchers[platform]
	if !ok {
		return false
	}
	_, ok = d.(RedditEntityStatusToggler)
	return ok
}

// ToggleRedditEntityStatus pauses or resumes one ad group or ad through the dispatcher's
// RedditEntityStatusToggler, under the campaign toggle's total deadline.
func (o *Orchestrator) ToggleRedditEntityStatus(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, kind, id, status, expected string, beforeWrite MetaAdSetBeforeWrite) (*model.RedditEntityStatusResult, error) {
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", domain.ErrRedditEntityStatusUnsupported, platform)
	}
	toggler, ok := d.(RedditEntityStatusToggler)
	if !ok {
		return nil, fmt.Errorf("%w: %s", domain.ErrRedditEntityStatusUnsupported, platform)
	}
	if campaign == nil || strings.TrimSpace(campaign.PlatformCampaignID) == "" {
		return nil, ErrCampaignNotProvisioned
	}
	callCtx, cancel := context.WithTimeout(ctx, toggleCallTimeout)
	defer cancel()
	start := time.Now()
	res, terr := toggler.ToggleRedditEntityStatus(callCtx, projectID, platform, campaign, kind, id, status, expected, beforeWrite)
	// One literal constant per call site: the metrics test resolves each recordUpstream token.
	if kind == model.RedditEntityAdGroup {
		o.recordUpstream(ctx, platform, opToggleRedditAdGroupStatus, start, terr)
	} else {
		o.recordUpstream(ctx, platform, opToggleRedditAdStatus, start, terr)
	}
	if terr != nil {
		return nil, terr
	}
	if res == nil {
		return nil, fmt.Errorf("%s entity toggler returned a nil result with no error", platform)
	}
	return res, nil
}

// redditEntityStatusEnabled reports whether this deployment opted in to the Reddit per-entity
// levers (cs#900). Read per call; only the exact value "true" enables them.
func redditEntityStatusEnabled() bool {
	return os.Getenv(constants.EnvRedditEntityStatusEnabled) == "true"
}

// redditEntityPauseRecord adds id to the kind's deliberate-pause record (paused) or removes it.
func redditEntityPauseRecord(kind, id string, paused bool) metaPauseRecord {
	return metaPauseRecord{
		apply: func(r json.RawMessage) (json.RawMessage, error) {
			return model.WithRedditUserPausedEntity(r, kind, id, paused)
		},
		holds: func(r json.RawMessage) bool { return model.RedditEntityHeldPaused(r, kind, id) == paused },
		actor: "toggle reddit " + strings.ReplaceAll(kind, "_", " ") + " status",
	}
}

// ToggleRedditAdGroupStatus pauses or resumes ONE recorded ad group of a Reddit campaign (cs#900).
func (s *BriefService) ToggleRedditAdGroupStatus(ctx context.Context, p *briefs.ToggleRedditAdGroupStatusPayload) (*briefs.RedditEntityStatusChange, error) {
	return s.toggleRedditEntityStatus(ctx, model.RedditEntityAdGroup, p.ProjectID, p.BriefID, p.CampaignID, p.AdGroupID, p.Status, p.ExpectedStatus, p.IfMatch)
}

// ToggleRedditAdStatus pauses or resumes ONE recorded ad of a Reddit campaign (cs#900).
func (s *BriefService) ToggleRedditAdStatus(ctx context.Context, p *briefs.ToggleRedditAdStatusPayload) (*briefs.RedditEntityStatusChange, error) {
	return s.toggleRedditEntityStatus(ctx, model.RedditEntityAd, p.ProjectID, p.BriefID, p.CampaignID, p.AdID, p.Status, p.ExpectedStatus, p.IfMatch)
}

// toggleRedditEntityStatus is ToggleMetaAdStatus for one Reddit ad group or ad (cs#900): the same
// If-Match, claim, cooldown and record contract, and the same record machinery
// (writeMetaAdSetRecord and its helpers, driven by redditEntityPauseRecord). Every entity the lever
// accepts is one the campaign cascade addresses, so every pause is recorded. The record is
//   - SET (the id added) before the pause is sent, or after ALREADY_IN_STATE;
//   - WITHDRAWN only when that write definitely changed nothing;
//   - CLEARED (the id removed) only by a CONFIRMED resume here.
//
// expectedStatus (#910, optional) is checked by the toggler against its pre-write read, before
// beforeWrite: a mismatch is ErrRedditEntityStatusChanged with no record write and nothing sent.
func (s *BriefService) toggleRedditEntityStatus(ctx context.Context, kind, projectID, briefID, campaignID, entityID, status string, expectedStatus, ifMatch *string) (*briefs.RedditEntityStatusChange, error) {
	noun := redditAdLeverNoun
	if kind == model.RedditEntityAdGroup {
		noun = redditAdGroupLever
	}
	if !redditEntityStatusEnabled() {
		return nil, &briefs.BadRequestError{Code: "400", Message: fmt.Sprintf("per-%s status changes are disabled on this deployment (%s is not \"true\"); pause the campaign instead, or ask an operator to enable it", noun.one, constants.EnvRedditEntityStatusEnabled)}
	}
	_, campaignRepo, _, orch, err := s.ready()
	if err != nil {
		return nil, err
	}
	version, err := parseBriefIfMatch(ifMatch)
	if err != nil {
		return nil, err
	}
	if status != model.MetaAdSetStatusActive && status != model.MetaAdSetStatusPaused {
		return nil, &briefs.BadRequestError{Code: "400", Message: "status must be 'ACTIVE' or 'PAUSED'"}
	}
	expected := ""
	if expectedStatus != nil {
		expected = *expectedStatus
		if expected != model.MetaAdSetStatusActive && expected != model.MetaAdSetStatusPaused {
			return nil, &briefs.BadRequestError{Code: "400", Message: "expected_status must be 'ACTIVE' or 'PAUSED'"}
		}
	}
	existing, gerr := campaignRepo.GetCampaign(ctx, projectID, briefID, campaignID)
	if gerr != nil {
		return nil, mapBriefErr(gerr)
	}
	if existing.Version != version {
		return nil, &briefs.PreconditionFailedError{Code: "412", Message: "the supplied ETag does not match the current version"}
	}
	if !orch.SupportsRedditEntityToggle(existing.Platform) {
		return nil, &briefs.BadRequestError{Code: "400", Message: noun.one + " status changes are supported for Reddit campaigns only"}
	}
	pauseDegraded := existing.Status == model.CampaignStatusCreatedDegraded && status == model.MetaAdSetStatusPaused
	if !model.CampaignStatusToggleable(existing.Status) && !pauseDegraded {
		msg := "campaign is not in a toggleable state (it is still provisioning or needs reconciliation); resolve its status before changing its " + noun.many
		if existing.Status == model.CampaignStatusCreatedDegraded {
			msg = "campaign still needs reconciliation, so its " + noun.many + " cannot be activated; they can be PAUSED to stop any spend"
		}
		return nil, &briefs.ConflictError{Code: "409", Message: msg}
	}
	if strings.TrimSpace(existing.PlatformCampaignID) == "" {
		return nil, &briefs.ConflictError{Code: "409", Message: "campaign is not fully provisioned — it has no platform campaign id yet, so it has no " + noun.many + " to change"}
	}

	onRecord := model.RedditEntityHeldPaused(existing.Result, kind, entityID)
	setRecord := status == model.MetaAdSetStatusPaused && !onRecord
	clearRecord := status == model.MetaAdSetStatusActive && onRecord
	setRec, clearRec := redditEntityPauseRecord(kind, entityID, true), redditEntityPauseRecord(kind, entityID, false)

	_, lockToken, cerr := campaignRepo.ClaimCampaignVersion(ctx, projectID, briefID, campaignID, version)
	if cerr != nil {
		return nil, mapBriefErr(cerr)
	}
	releaseNow := true
	defer func() {
		if releaseNow {
			_ = campaignRepo.ReleaseCampaignLock(ctx, lockToken)
		}
	}()

	row, curVersion := existing, version
	var intentErr error
	intentRecorded, recordUnknown := false, false
	var beforeWrite MetaAdSetBeforeWrite
	if setRecord {
		beforeWrite = func(hctx context.Context) error {
			updated, perr := s.writeMetaAdSetRecord(hctx, campaignRepo, row, setRec, curVersion, &lockToken)
			switch {
			case perr == nil:
				row, curVersion, intentRecorded = updated, updated.Version, true
				return nil
			case errors.Is(perr, errMetaAdSetClaimLost):
				intentErr = perr
				return perr
			case errors.Is(perr, errMetaAdSetRecordUnknown):
				// As on the Meta levers: the record may have landed, so the pause is sent anyway
				// (pausing never spends) and the record is settled after Reddit answers.
				slog.WarnContext(ctx, "reddit pause record write is unconfirmed; sending the pause anyway (fail-safe)",
					"project_id", projectID, "campaign_id", campaignID, "entity", kind, "entity_id", entityID, "error", perr)
				recordUnknown = true
				return nil
			default:
				intentErr = perr
				return perr
			}
		}
	}
	logFields := []any{"project_id", projectID, "brief_id", briefID, "campaign_id", campaignID,
		"entity", kind, "entity_id", entityID, "requested_status", status, "expected_status", expected}

	res, terr := orch.ToggleRedditEntityStatus(ctx, projectID, existing.Platform, existing, kind, entityID, status, expected, beforeWrite)
	if terr != nil {
		var unconfirmed interface{ Unconfirmed() bool }
		if errors.As(terr, &unconfirmed) && unconfirmed.Unconfirmed() {
			slog.WarnContext(ctx, "reddit entity status change is UNCONFIRMED (the platform may or may not reflect it)",
				append(logFields, "pause_on_record", intentRecorded || onRecord, "error", safeErrSummary(terr))...)
			return nil, s.answerUnconfirmedPauseWrite(ctx, noun, campaignRepo, row, setRec, curVersion, &lockToken, recordUnknown, &releaseNow, logFields)
		}
		if errors.Is(intentErr, errMetaAdSetClaimLost) {
			slog.ErrorContext(ctx, "reddit pause not sent: its record could not be reconciled and the campaign's claim was lost",
				append(logFields, "error", intentErr)...)
			return nil, noun.errClaimLost()
		}
		if intentErr != nil {
			slog.ErrorContext(ctx, "reddit pause not sent: recording the deliberate pause on the campaign row failed",
				append(logFields, "error", intentErr)...)
			if errors.Is(intentErr, domain.ErrPreconditionFailed) || errors.Is(intentErr, domain.ErrNotFound) {
				return nil, &briefs.ConflictError{Code: "409", Message: "this campaign was modified or deleted by another request, so the " + noun.one + "'s pause was not sent — nothing was changed on Reddit; read the campaign for a fresh ETag before retrying"}
			}
			return nil, &briefs.ConnServiceUnavailableError{Code: "503", Message: "the " + noun.one + "'s pause could not be recorded on the campaign, so it was not sent — nothing was changed on Reddit"}
		}
		if intentRecorded || recordUnknown {
			if werr := s.withdrawMetaAdSetRecord(ctx, campaignRepo, row, curVersion, &lockToken, recordUnknown, setRec, clearRec); werr != nil {
				slog.ErrorContext(ctx, "reddit pause was not applied, and withdrawing its deliberate-pause record failed; the campaign may report it deliberately paused while it is active",
					append(logFields, "error", werr, "platform_error", safeErrSummary(terr))...)
				return nil, &briefs.ConnServiceUnavailableError{Code: "503", Message: "the " + noun.one + "'s pause was not applied on Reddit, but the pause recorded on the campaign could not be withdrawn: it may be held as deliberately paused while it is active — resume it here to clear the record"}
			}
		}
		return nil, s.classifyRedditEntityError(ctx, noun, projectID, briefID, campaignID, existing.Platform, terr)
	}
	switch res.Outcome {
	case model.MetaAdSetApplied, model.MetaAdSetAlreadyInState:
	default:
		slog.ErrorContext(ctx, "reddit entity toggle returned an unrecognised outcome; reporting it as UNCONFIRMED", logFields...)
		return nil, s.answerUnconfirmedPauseWrite(ctx, noun, campaignRepo, row, setRec, curVersion, &lockToken, recordUnknown, &releaseNow, logFields)
	}
	applied := res.Outcome == model.MetaAdSetApplied
	switch {
	case recordUnknown:
		updated, perr := s.settleMetaAdSetRecord(ctx, campaignRepo, row, setRec, curVersion, &lockToken)
		if perr != nil {
			slog.ErrorContext(ctx, "reddit entity is paused on the platform but its deliberate-pause record could not be settled",
				append(logFields, "outcome", res.Outcome, "error", perr)...)
			return nil, pauseRecordErr(noun, perr, applied, "paused")
		}
		row, curVersion = updated, updated.Version
	case setRecord && !intentRecorded:
		pctx, cancel := persistCtxFor(ctx)
		updated, perr := s.writeMetaAdSetRecord(pctx, campaignRepo, row, setRec, curVersion, &lockToken)
		cancel()
		if perr != nil {
			slog.ErrorContext(ctx, "reddit entity is paused on the platform but recording the deliberate pause failed",
				append(logFields, "outcome", res.Outcome, "error", perr)...)
			return nil, pauseRecordErr(noun, perr, applied, "paused")
		}
		row, curVersion = updated, updated.Version
	case clearRecord:
		pctx, cancel := persistCtxFor(ctx)
		updated, perr := s.writeMetaAdSetRecord(pctx, campaignRepo, row, clearRec, curVersion, &lockToken)
		cancel()
		if perr != nil {
			slog.ErrorContext(ctx, "reddit entity is active on the platform but clearing its deliberate-pause record failed",
				append(logFields, "outcome", res.Outcome, "error", perr)...)
			return nil, pauseRecordErr(noun, perr, applied, "resumed")
		}
		row, curVersion = updated, updated.Version
	case applied:
		if _, verr := campaignRepo.VerifyClaimedVersion(ctx, projectID, briefID, campaignID, curVersion, lockToken); verr != nil {
			slog.ErrorContext(ctx, "reddit entity status changed on the platform but the campaign row could not be verified at the claimed version",
				append(logFields, "error", verr)...)
			if errors.Is(verr, domain.ErrPreconditionFailed) || errors.Is(verr, domain.ErrNotFound) {
				return nil, &briefs.ConflictError{Code: "409", Message: "the " + noun.one + "'s status was changed on Reddit, but this campaign was modified or deleted by another request meanwhile; " + noun.repeatAdvice()}
			}
			return nil, &briefs.ConnServiceUnavailableError{Code: "503", Message: "the " + noun.one + "'s status was changed on Reddit, but verifying the campaign row failed; " + noun.repeatAdvice()}
		}
	}
	return &briefs.RedditEntityStatusChange{
		CampaignID:         campaignID,
		Entity:             kind,
		EntityID:           entityID,
		RequestedStatus:    status,
		Outcome:            res.Outcome,
		PreviousStatus:     optionalString(res.PreviousStatus),
		DeliberatelyPaused: model.RedditEntityHeldPaused(row.Result, kind, entityID),
		Etag:               optStr(briefETag(curVersion)),
	}, nil
}

// classifyRedditEntityError maps an orchestrator failure of a Reddit per-entity toggle onto this
// service's error set, as classifyMetaAdSetError does for Meta. Upstream text is logged (bounded),
// never returned: every client message is a fixed sentence.
func (s *BriefService) classifyRedditEntityError(ctx context.Context, n metaLeverNoun, projectID, briefID, campaignID string, platform model.Provider, aerr error) error {
	failed := "the " + n.one + "'s status could not be changed; nothing was changed on Reddit"
	const nothing = " — nothing was changed"
	logFields := []any{"project_id", projectID, "brief_id", briefID, "campaign_id", campaignID, "platform", platform, "op", "toggle_reddit_" + strings.ReplaceAll(n.one, " ", "_") + "_status"}
	switch {
	case errors.Is(aerr, domain.ErrRedditEntityStatusUnsupported):
		return &briefs.BadRequestError{Code: "400", Message: n.one + " status changes are supported for Reddit campaigns only"}
	case errors.Is(aerr, domain.ErrRedditEntityInvalid):
		return &briefs.BadRequestError{Code: "400", Message: "the " + n.one + " id must be a Reddit id: 1-64 letters, digits or underscores"}
	case errors.Is(aerr, domain.ErrRedditEntityNotRecorded):
		return &briefs.ConflictError{Code: "409", Message: "only an " + n.one + " this service created for the campaign can be paused or resumed here (an adopted campaign records none); change any other in Reddit Ads Manager" + nothing}
	case errors.Is(aerr, domain.ErrRedditEntityNotInCampaign):
		slog.WarnContext(ctx, "reddit entity refused: Reddit does not report it under this campaign", append(logFields, "error", safeErrSummary(aerr))...)
		return &briefs.ConflictError{Code: "409", Message: "Reddit does not report the " + n.one + " under this campaign as this service recorded it" + nothing}
	case errors.Is(aerr, domain.ErrRedditEntityStatusChanged):
		slog.InfoContext(ctx, "reddit entity toggle refused: its configured_status is not the one the caller expected", append(logFields, "error", safeErrSummary(aerr))...)
		return &briefs.ConflictError{Code: "409", Message: "the " + n.one + "'s status on Reddit is not the expected_status this call sent — it changed after you read it; re-read list-reddit-campaign-entities and decide again" + nothing}
	case errors.Is(aerr, domain.ErrRedditEntityUnwritable):
		return &briefs.ConflictError{Code: "409", Message: "the " + n.one + " is archived or deleted on Reddit, so its status cannot be changed" + nothing}
	case errors.Is(aerr, domain.ErrStoredPlatformIDInvalid):
		slog.WarnContext(ctx, "reddit entity toggle blocked: the campaign row's stored platform id is not a valid Reddit id", append(logFields, "error", safeErrSummary(aerr))...)
		return &briefs.ConflictError{Code: "409", Message: "the campaign's stored Reddit id is not valid, so its " + n.many + " cannot be addressed" + nothing}
	case errors.Is(aerr, ErrCampaignNotProvisioned):
		return &briefs.ConflictError{Code: "409", Message: "campaign is not fully provisioned — it has no platform campaign id yet, so it has no " + n.many + " to change"}
	case errors.Is(aerr, ErrCampaignAccountMismatch):
		slog.WarnContext(ctx, "reddit entity toggle blocked: the campaign or entity belongs to a different ad account than the current connection", append(logFields, "error", safeErrSummary(aerr))...)
		return &briefs.ConflictError{Code: "409", Message: "the campaign belongs to a different ad account than this project's current connection — reconnect the original account first" + nothing}
	case errors.Is(aerr, domain.ErrSystemConnectionNotUsable):
		slog.ErrorContext(ctx, "the LF system connection is not usable; reddit entity toggles are failing for every project without its own connection",
			"project_id", projectID, "platform", platform, "reason", unusableConnectionReason(aerr))
		return &briefs.InternalServerError{Code: "500", Message: failed}
	case errors.Is(aerr, domain.ErrSystemConnectionMissing):
		slog.ErrorContext(ctx, "the LF system connection is not installed; reddit entity toggles are failing while force-system mode is on",
			"project_id", projectID, "platform", platform)
		return &briefs.InternalServerError{Code: "500", Message: failed}
	case errors.Is(aerr, domain.ErrServiceDefect):
		slog.ErrorContext(ctx, "reddit entity toggle blocked by a defect in this service",
			"project_id", projectID, "platform", platform, "reason", unusableConnectionReason(aerr))
		return &briefs.InternalServerError{Code: "500", Message: failed}
	case errors.Is(aerr, domain.ErrCredentialDecryptionFailed):
		slog.ErrorContext(ctx, "stored credentials failed authenticated decryption; reddit entity toggle cannot proceed",
			"project_id", credentialOwnerProject(aerr, projectID), "requested_by_project_id", projectID, "platform", platform)
		return &briefs.InternalServerError{Code: "500", Message: failed}
	case errors.Is(aerr, domain.ErrAccountNotSelected):
		return &briefs.ConflictError{Code: "409", Message: "this project's Reddit connection has no ad account selected — save an ad account id on the connection first" + nothing}
	case errors.Is(aerr, domain.ErrConnectionAbsent):
		return &briefs.NotFoundError{Code: "404", Message: "this project has no connection for the campaign's ad platform; connect Reddit before changing its " + n.many}
	case errors.Is(aerr, domain.ErrConnectionNotUsable):
		slog.WarnContext(ctx, "connection is not usable for a reddit entity toggle",
			"project_id", projectID, "platform", platform, "reason", unusableConnectionReason(aerr))
		return &briefs.ConflictError{Code: "409", Message: "this project's Reddit connection is not usable — check that it is active, that its stored credential is complete, and that an ad account is selected" + nothing}
	default:
		slog.WarnContext(ctx, "reddit entity toggle failed upstream", append(logFields, "error", safeErrSummary(aerr))...)
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: failed}
	}
}
