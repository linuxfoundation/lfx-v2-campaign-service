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
)

// PlacementsReader is an OPTIONAL dispatcher capability (#1028, Google Ads only): read one
// campaign's placements over the account monitor's trailing-days window. Type-asserted, so a
// dispatcher without it yields ErrPlacementsUnsupported → 400. campaign is the persisted row, so
// the adapter can enforce provenance and the account-identity invariant before the platform is
// contacted.
type PlacementsReader interface {
	ReadPlacements(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, days int) (*model.CampaignPlacements, error)
}

// opReadPlacements labels the read's upstream latency (recordUpstream).
const opReadPlacements = "read_placements"

// placementsReadFailed is the one client message for every failure an operator cannot act on
// beyond a retry or a page to the platform team; the specifics go to the log only.
const placementsReadFailed = "the campaign's placements could not be read"

// placementsUnsupportedMessage is the 400 for another platform or campaign type.
const placementsUnsupportedMessage = "placements apply to Google Ads Display, Demand Gen and Performance Max campaigns only"

// defaultPlacementsDays is the window when the caller names none. The design declares no Default
// (it would make the generated client always send days=0), so the service applies it.
const defaultPlacementsDays = 30

// ReadCampaignPlacements reads one campaign's placements from its ad platform (#1028).
// ReadCampaignResultsByChannel's twin: the same pre-platform guard, call timeout and nil-result
// guard. A pure read.
func (o *Orchestrator) ReadCampaignPlacements(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, days int) (*model.CampaignPlacements, error) {
	if campaign == nil || strings.TrimSpace(campaign.PlatformCampaignID) == "" {
		return nil, ErrCampaignNotProvisioned
	}
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", domain.ErrPlacementsUnsupported, platform)
	}
	reader, ok := d.(PlacementsReader)
	if !ok {
		return nil, fmt.Errorf("%w: %s", domain.ErrPlacementsUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, metricsCallTimeout)
	defer cancel()
	start := time.Now()
	pl, rerr := reader.ReadPlacements(callCtx, projectID, platform, campaign, days)
	o.recordUpstream(ctx, platform, opReadPlacements, start, rerr)
	if rerr != nil {
		return nil, rerr
	}
	if pl == nil {
		return nil, fmt.Errorf("%s placements reader returned a nil result with no error", platform)
	}
	return pl, nil
}

// GetCampaignPlacements reads a Google Ads campaign's placements (#1028, C21).
//
// A pure read in both directions, like GetCampaignResultsByChannel: the platform is never
// written and the result is never persisted, so there is no If-Match, ETag or index event, and
// no feature flag.
func (s *BriefService) GetCampaignPlacements(ctx context.Context, p *briefs.GetCampaignPlacementsPayload) (*briefs.CampaignPlacements, error) {
	days := defaultPlacementsDays
	if p.Days != nil {
		days = *p.Days
	}
	// The design bounds it; re-checked so the window arithmetic never depends on one caller.
	if err := validateMonitorDays(days); err != nil {
		return nil, &briefs.BadRequestError{Code: "400", Message: domain.ErrMonitorDaysInvalid.Error()}
	}
	_, campaignRepo, _, orch, err := s.ready()
	if err != nil {
		return nil, err
	}
	// The (project, brief, campaign) triple is the ownership guard, as for every sibling.
	existing, gerr := campaignRepo.GetCampaign(ctx, p.ProjectID, p.BriefID, p.CampaignID)
	if gerr != nil {
		return nil, mapBriefErr(gerr)
	}
	// Refused here, before the orchestrator, so the answer does not depend on which dispatchers
	// this deployment happens to register.
	if existing.Platform != model.ProviderGoogleAds {
		return nil, &briefs.BadRequestError{Code: "400", Message: placementsUnsupportedMessage}
	}
	pl, rerr := orch.ReadCampaignPlacements(ctx, p.ProjectID, existing.Platform, existing, days)
	if rerr != nil {
		return nil, classifyPlacementsError(ctx, p.ProjectID, p.BriefID, p.CampaignID, existing.Platform, rerr)
	}
	return placementsToAPI(pl), nil
}

// placementsToAPI converts the read to the wire shape. placements and missing_fields are always
// non-nil, so an empty read serialises as `[]`, never `null`. A metric the view does not report
// (nil) is absent from the row, never zero.
func placementsToAPI(pl *model.CampaignPlacements) *briefs.CampaignPlacements {
	out := &briefs.CampaignPlacements{
		CampaignID:         pl.CampaignID,
		PlatformCampaignID: pl.PlatformCampaignID,
		Platform:           string(pl.Platform),
		CampaignType:       pl.CampaignType,
		Source:             pl.Source,
		MissingFields:      append([]string{}, pl.MissingFields...),
		Days:               pl.Days,
		WindowStart:        pl.WindowStart.UTC().Format(time.DateOnly),
		WindowEnd:          pl.WindowEnd.UTC().Format(time.DateOnly),
		Currency:           optionalString(pl.Currency),
		ReadAt:             pl.ReadAt.UTC().Format(time.RFC3339),
		Placements:         make([]*briefs.PlacementRow, 0, len(pl.Placements)),
		Truncated:          pl.Truncated,
	}
	for _, r := range pl.Placements {
		out.Placements = append(out.Placements, &briefs.PlacementRow{
			Placement:     r.Placement,
			PlacementType: r.PlacementType,
			DisplayName:   optionalString(r.DisplayName),
			TargetURL:     optionalString(r.TargetURL),
			AdGroupID:     optionalString(r.AdGroupID),
			Impressions:   r.Impressions,
			Clicks:        r.Clicks,
			CostMicros:    r.CostMicros,
			Conversions:   r.Conversions,
		})
	}
	return out
}

// classifyPlacementsError maps a read failure to the declared statuses. The arms and their order
// are classifyAdStrengthError's, whose comments give the reasons.
func classifyPlacementsError(ctx context.Context, projectID, briefID, campaignID string, platform model.Provider, rerr error) error {
	logFields := []any{"project_id", projectID, "brief_id", briefID, "campaign_id", campaignID, "platform", platform}
	switch {
	case errors.Is(rerr, domain.ErrPlacementsUnsupported):
		return &briefs.BadRequestError{Code: "400", Message: placementsUnsupportedMessage}
	case errors.Is(rerr, ErrCampaignNotProvisioned):
		return &briefs.ConflictError{Code: "409", Message: "campaign is not fully provisioned — it has no platform campaign id yet"}
	case errors.Is(rerr, domain.ErrPlatformCampaignAbsent):
		slog.WarnContext(ctx, "placements read: google holds no live campaign with this id", logFields...)
		return &briefs.NotFoundError{Code: "404", Message: "Google holds no live campaign with this id — it may have been removed or deleted upstream"}
	case errors.Is(rerr, domain.ErrCampaignProvenanceUnknown):
		slog.WarnContext(ctx, "placements read blocked: campaign does not record which customer it was created under",
			append(logFields, "error", safeErrSummary(rerr))...)
		return &briefs.ConflictError{Code: "409", Message: "this campaign does not record which ad account it was created under, so its placements cannot be read safely — it must be re-dispatched first"}
	case errors.Is(rerr, ErrCampaignAccountMismatch), errors.Is(rerr, domain.ErrCampaignAccountMismatch):
		slog.WarnContext(ctx, "placements read blocked: campaign belongs to a different customer than the current connection",
			append(logFields, "error", safeErrSummary(rerr))...)
		return &briefs.ConflictError{Code: "409", Message: "the campaign belongs to a different ad account than this project's current connection — reconnect the original account to read its placements"}
	case errors.Is(rerr, domain.ErrSystemConnectionNotUsable):
		slog.ErrorContext(ctx, "the LF system connection is not usable; placements reads are failing for every project without its own connection",
			append(logFields, "reason", unusableConnectionReason(rerr))...)
		return &briefs.InternalServerError{Code: "500", Message: placementsReadFailed}
	case errors.Is(rerr, domain.ErrSystemConnectionMissing):
		slog.ErrorContext(ctx, "the LF system connection is not installed; placements reads are failing while force-system mode is on", logFields...)
		return &briefs.InternalServerError{Code: "500", Message: placementsReadFailed}
	case errors.Is(rerr, domain.ErrNotFound):
		return &briefs.NotFoundError{Code: "404", Message: "this project has no Google Ads connection; connect it before reading placements"}
	case errors.Is(rerr, domain.ErrCredentialDecryptionFailed):
		// No error text: the chain ends in the Encryptor's own error.
		slog.ErrorContext(ctx, "placements read blocked: stored credentials could not be decrypted",
			"project_id", credentialOwnerProject(rerr, projectID), "requested_by_project_id", projectID,
			"brief_id", briefID, "campaign_id", campaignID, "platform", platform)
		return &briefs.InternalServerError{Code: "500", Message: placementsReadFailed}
	case errors.Is(rerr, domain.ErrAccountNotSelected):
		slog.WarnContext(ctx, "placements read blocked: no ad account selected on the connection",
			append(logFields, "reason", unusableConnectionReason(rerr))...)
		return &briefs.ConflictError{Code: "409", Message: "this project's Google Ads connection has no ad account selected — save one before reading placements"}
	case errors.Is(rerr, domain.ErrConnectionNotUsable):
		slog.WarnContext(ctx, "placements read blocked: the connection is not usable",
			append(logFields, "reason", unusableConnectionReason(rerr))...)
		return &briefs.ConflictError{Code: "409", Message: "this project's Google Ads connection is not usable — reconnect it before reading placements"}
	default:
		slog.WarnContext(ctx, "placements read failed upstream", append(logFields, "error", safeErrSummary(rerr))...)
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: placementsReadFailed}
	}
}
