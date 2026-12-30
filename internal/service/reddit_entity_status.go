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

// toggleRedditEntityStatus is ToggleMetaAdStatus for one Reddit ad group or ad (cs#900): runPauseLever's
// contract, driven by redditEntityPauseRecord. Every entity the lever accepts is one the campaign cascade
// addresses, so every pause is recorded.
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
	existing, err := loadPauseLeverCampaign(ctx, campaignRepo, noun, projectID, briefID, campaignID, version, status,
		orch.SupportsRedditEntityToggle, noun.one+" status changes are supported for Reddit campaigns only")
	if err != nil {
		return nil, err
	}
	var previous string
	row, outcome, err := s.runPauseLever(ctx, campaignRepo, pauseLever{
		noun: noun, projectID: projectID, briefID: briefID, campaignID: campaignID, status: status,
		entity: []any{"entity", kind, "entity_id", entityID, "expected_status", expected}, existing: existing, version: version,
		tracked: true,
		held:    model.RedditEntityHeldPaused(existing.Result, kind, entityID),
		setRec:  redditEntityPauseRecord(kind, entityID, true), clearRec: redditEntityPauseRecord(kind, entityID, false),
		toggle: func(beforeWrite MetaAdSetBeforeWrite) (string, error) {
			res, terr := orch.ToggleRedditEntityStatus(ctx, projectID, existing.Platform, existing, kind, entityID, status, expected, beforeWrite)
			if terr != nil {
				return "", terr
			}
			previous = res.PreviousStatus
			return res.Outcome, nil
		},
		classify: func(terr error) error {
			return s.classifyRedditEntityError(ctx, noun, projectID, briefID, campaignID, existing.Platform, terr)
		},
	})
	if err != nil {
		return nil, err
	}
	return &briefs.RedditEntityStatusChange{
		CampaignID:         campaignID,
		Entity:             kind,
		EntityID:           entityID,
		RequestedStatus:    status,
		Outcome:            outcome,
		PreviousStatus:     optionalString(previous),
		DeliberatelyPaused: model.RedditEntityHeldPaused(row.Result, kind, entityID),
		Etag:               optStr(briefETag(row.Version)),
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
