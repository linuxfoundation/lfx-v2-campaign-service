// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// RedditEntityLister is an OPTIONAL dispatcher capability (cs#911, Reddit only): list the ad
// groups and ads the create recorded for a campaign, each read live with the per-entity levers'
// ownership checks. A PURE READ: no upstream mutation, nothing written to the row. One entity that
// cannot be read, or that Reddit reports elsewhere, is an entry of its own, never an error; an
// error is a fault of the whole read (the stored id, the connection, provenance).
type RedditEntityLister interface {
	ListRedditCampaignEntities(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign) (*model.RedditCampaignEntities, error)
}

// SupportsRedditEntityList reports whether platform's dispatcher implements RedditEntityLister.
func (o *Orchestrator) SupportsRedditEntityList(platform model.Provider) bool {
	d, ok := o.dispatchers[platform]
	if !ok {
		return false
	}
	_, ok = d.(RedditEntityLister)
	return ok
}

// ListRedditCampaignEntities reads a campaign's recorded ad groups and ads through the
// dispatcher's RedditEntityLister, under the metrics reads' deadline. A row with no platform
// campaign id is refused without contacting anything.
func (o *Orchestrator) ListRedditCampaignEntities(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign) (*model.RedditCampaignEntities, error) {
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", domain.ErrRedditEntityStatusUnsupported, platform)
	}
	lister, ok := d.(RedditEntityLister)
	if !ok {
		return nil, fmt.Errorf("%w: %s", domain.ErrRedditEntityStatusUnsupported, platform)
	}
	if campaign == nil || strings.TrimSpace(campaign.PlatformCampaignID) == "" {
		return nil, ErrCampaignNotProvisioned
	}
	callCtx, cancel := context.WithTimeout(ctx, metricsCallTimeout)
	defer cancel()
	start := time.Now()
	out, lerr := lister.ListRedditCampaignEntities(callCtx, projectID, platform, campaign)
	if lerr == nil && out == nil {
		lerr = fmt.Errorf("%s entity lister returned a nil result with no error", platform)
	}
	if lerr != nil {
		o.recordUpstream(ctx, platform, opListRedditEntities, start, lerr)
		return nil, lerr
	}
	// One entity's failure never fails the read, so it would otherwise leave no trace: a full
	// Reddit outage would answer 200 with every entry unknown and record the call ok. Each entry
	// that is not read is logged, and any unknown one records the call as an error.
	unknown := logRedditEntityListFaults(ctx, projectID, campaign.ID, out.Entities)
	var outcomeErr error
	if unknown > 0 {
		outcomeErr = fmt.Errorf("%d of %d reddit entities could not be read", unknown, len(out.Entities))
	}
	o.recordUpstream(ctx, platform, opListRedditEntities, start, outcomeErr)
	if out.Entities == nil {
		out.Entities = []model.RedditEntityListEntry{}
	}
	return out, nil
}

// logRedditEntityListFaults logs every entry Reddit was not read for — kind, id, read state and,
// for a failed read, a bounded error summary; never Reddit's name — and returns how many are
// unknown. A conflict is logged but is not a failed call: Reddit answered.
func logRedditEntityListFaults(ctx context.Context, projectID, campaignID string, entries []model.RedditEntityListEntry) int {
	unknown := 0
	for _, e := range entries {
		if e.ReadState == model.RedditEntityReadOK {
			continue
		}
		if e.ReadState == model.RedditEntityReadUnknown {
			unknown++
		}
		slog.WarnContext(ctx, "reddit entity list: an entity was not read",
			"project_id", projectID, "campaign_id", campaignID, "entity", e.Kind, "entity_id", e.ID,
			"read_state", e.ReadState, "reason", e.Reason, "error", safeErrSummary(e.Err))
	}
	return unknown
}

// ListRedditCampaignEntities lists a Reddit campaign's recorded ad groups and ads
// (list-reddit-campaign-entities, cs#911): the read the Optimize screen needs to show the
// per-entity levers. Gated by the levers' flag; nothing is written. The ETag is the version of
// the row the deliberate-pause records were read from, the If-Match the levers then take.
func (s *BriefService) ListRedditCampaignEntities(ctx context.Context, p *briefs.ListRedditCampaignEntitiesPayload) (*briefs.RedditCampaignEntities, error) {
	if !redditEntityStatusEnabled() {
		return nil, &briefs.BadRequestError{Code: "400", Message: fmt.Sprintf("listing a Reddit campaign's ad groups and ads is disabled on this deployment (%s is not \"true\")", constants.EnvRedditEntityStatusEnabled)}
	}
	_, campaignRepo, _, orch, err := s.ready()
	if err != nil {
		return nil, err
	}
	existing, gerr := campaignRepo.GetCampaign(ctx, p.ProjectID, p.BriefID, p.CampaignID)
	if gerr != nil {
		return nil, mapBriefErr(gerr)
	}
	if !orch.SupportsRedditEntityList(existing.Platform) {
		return nil, &briefs.BadRequestError{Code: "400", Message: "ad groups and ads are listed for Reddit campaigns only"}
	}
	res, lerr := orch.ListRedditCampaignEntities(ctx, p.ProjectID, existing.Platform, existing)
	if lerr != nil {
		return nil, s.classifyRedditEntityListError(ctx, p.ProjectID, p.BriefID, p.CampaignID, existing.Platform, lerr)
	}
	out := &briefs.RedditCampaignEntities{
		CampaignID:         p.CampaignID,
		PlatformCampaignID: res.PlatformCampaignID,
		ReadAt:             res.ReadAt.UTC().Format(time.RFC3339),
		Entities:           make([]*briefs.RedditCampaignEntity, 0, len(res.Entities)),
		Truncated:          res.Truncated,
		Etag:               optStr(briefETag(existing.Version)),
	}
	for _, e := range res.Entities {
		out.Entities = append(out.Entities, redditCampaignEntity(e))
	}
	out.EntityCount = len(out.Entities)
	if out.EntityCount == 0 {
		out.Reason = optionalString(res.Reason)
	}
	return out, nil
}

// redditCampaignEntity renders one entry. Targeting is reported only in the design's vocabulary,
// and a status only on an entry Reddit was read for.
func redditCampaignEntity(e model.RedditEntityListEntry) *briefs.RedditCampaignEntity {
	out := &briefs.RedditCampaignEntity{
		ID:                 e.ID,
		Kind:               e.Kind,
		Name:               optionalString(e.Name),
		ParentAdGroupID:    optionalString(e.ParentAdGroupID),
		ReadState:          e.ReadState,
		DeliberatelyPaused: e.DeliberatelyPaused,
		Reason:             optionalString(e.Reason),
	}
	if e.Kind == model.RedditEntityAdGroup && (e.Targeting == "communities" || e.Targeting == "keywords") {
		out.Targeting = optionalString(e.Targeting)
	}
	if e.ReadState == model.RedditEntityReadOK {
		out.ConfiguredStatus = optionalString(e.ConfiguredStatus)
	} else {
		out.Name = nil
		if e.ReadState == model.RedditEntityReadUnknown && e.Name != "" {
			out.Name = optionalString(e.Name)
		}
	}
	return out
}

// classifyRedditEntityListError maps a failure of the whole read onto this service's error set,
// as classifyRedditEntityError does for the levers. Upstream text is logged (bounded), never
// returned.
func (s *BriefService) classifyRedditEntityListError(ctx context.Context, projectID, briefID, campaignID string, platform model.Provider, lerr error) error {
	const failed = "the campaign's ad groups and ads could not be read from Reddit"
	logFields := []any{"project_id", projectID, "brief_id", briefID, "campaign_id", campaignID, "platform", platform, "op", opListRedditEntities}
	switch {
	case errors.Is(lerr, domain.ErrRedditEntityStatusUnsupported):
		return &briefs.BadRequestError{Code: "400", Message: "ad groups and ads are listed for Reddit campaigns only"}
	case errors.Is(lerr, domain.ErrStoredPlatformIDInvalid):
		slog.WarnContext(ctx, "reddit entity list blocked: the campaign row's stored platform id is not a valid Reddit id", append(logFields, "error", safeErrSummary(lerr))...)
		return &briefs.ConflictError{Code: "409", Message: "the campaign's stored Reddit id is not valid, so its ad groups and ads cannot be read"}
	case errors.Is(lerr, ErrCampaignNotProvisioned):
		return &briefs.ConflictError{Code: "409", Message: "campaign is not fully provisioned — it has no platform campaign id yet, so it has no ad groups or ads to list"}
	case errors.Is(lerr, ErrCampaignAccountMismatch):
		slog.WarnContext(ctx, "reddit entity list blocked: the campaign belongs to a different ad account than the current connection", append(logFields, "error", safeErrSummary(lerr))...)
		return &briefs.ConflictError{Code: "409", Message: "the campaign belongs to a different ad account than this project's current connection — reconnect the original account first"}
	case errors.Is(lerr, domain.ErrSystemConnectionNotUsable):
		slog.ErrorContext(ctx, "the LF system connection is not usable; reddit entity lists are failing for every project without its own connection",
			"project_id", projectID, "platform", platform, "reason", unusableConnectionReason(lerr))
		return &briefs.InternalServerError{Code: "500", Message: failed}
	case errors.Is(lerr, domain.ErrSystemConnectionMissing):
		slog.ErrorContext(ctx, "the LF system connection is not installed; reddit entity lists are failing while force-system mode is on",
			"project_id", projectID, "platform", platform)
		return &briefs.InternalServerError{Code: "500", Message: failed}
	case errors.Is(lerr, domain.ErrServiceDefect):
		slog.ErrorContext(ctx, "reddit entity list blocked by a defect in this service",
			"project_id", projectID, "platform", platform, "reason", unusableConnectionReason(lerr))
		return &briefs.InternalServerError{Code: "500", Message: failed}
	case errors.Is(lerr, domain.ErrCredentialDecryptionFailed):
		slog.ErrorContext(ctx, "stored credentials failed authenticated decryption; reddit entity list cannot proceed",
			"project_id", credentialOwnerProject(lerr, projectID), "requested_by_project_id", projectID, "platform", platform)
		return &briefs.InternalServerError{Code: "500", Message: failed}
	case errors.Is(lerr, domain.ErrAccountNotSelected):
		return &briefs.ConflictError{Code: "409", Message: "this project's Reddit connection has no ad account selected — save an ad account id on the connection first"}
	case errors.Is(lerr, domain.ErrConnectionAbsent):
		return &briefs.NotFoundError{Code: "404", Message: "this project has no connection for the campaign's ad platform; connect Reddit before listing its ad groups and ads"}
	case errors.Is(lerr, domain.ErrConnectionNotUsable):
		slog.WarnContext(ctx, "connection is not usable for a reddit entity list",
			"project_id", projectID, "platform", platform, "reason", unusableConnectionReason(lerr))
		return &briefs.ConflictError{Code: "409", Message: "this project's Reddit connection is not usable — check that it is active, that its stored credential is complete, and that an ad account is selected"}
	default:
		slog.WarnContext(ctx, "reddit entity list failed", append(logFields, "error", safeErrSummary(lerr))...)
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: failed}
	}
}
