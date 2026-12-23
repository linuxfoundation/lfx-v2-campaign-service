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

// AssetResultsReader is an OPTIONAL dispatcher capability (#1034, Google Ads only): read one
// campaign's results per asset over the account monitor's trailing-days window. Type-asserted, so a
// dispatcher without it yields ErrAssetResultsUnsupported → 400. campaign is the persisted row, so
// the adapter can enforce provenance and the account-identity invariant before the platform is
// contacted.
type AssetResultsReader interface {
	ReadAssetResults(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, days int) (*model.CampaignAssetResults, error)
}

// opReadAssetResults labels the read's upstream latency (recordUpstream).
const opReadAssetResults = "read_asset_results"

// assetResultsReadFailed is the one client message for every failure an operator cannot act on
// beyond a retry or a page to the platform team; the specifics go to the log only.
const assetResultsReadFailed = "the campaign's results per asset could not be read"

// assetResultsUnsupportedMessage is the 400 for another platform or campaign type.
const assetResultsUnsupportedMessage = "results per asset apply to Google Ads Search, Demand Gen and Performance Max campaigns only"

// defaultAssetResultsDays is the window when the caller names none. The design declares no Default
// (it would make the generated client always send days=0), so the service applies it.
const defaultAssetResultsDays = 30

// ReadCampaignAssetResults reads one campaign's results per asset from its ad platform (#1034).
// ReadCampaignResultsByChannel's twin: the same pre-platform guard, call timeout and nil-result
// guard. A pure read.
func (o *Orchestrator) ReadCampaignAssetResults(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, days int) (*model.CampaignAssetResults, error) {
	if campaign == nil || strings.TrimSpace(campaign.PlatformCampaignID) == "" {
		return nil, ErrCampaignNotProvisioned
	}
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", domain.ErrAssetResultsUnsupported, platform)
	}
	reader, ok := d.(AssetResultsReader)
	if !ok {
		return nil, fmt.Errorf("%w: %s", domain.ErrAssetResultsUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, metricsCallTimeout)
	defer cancel()
	start := time.Now()
	pl, rerr := reader.ReadAssetResults(callCtx, projectID, platform, campaign, days)
	o.recordUpstream(ctx, platform, opReadAssetResults, start, rerr)
	if rerr != nil {
		return nil, rerr
	}
	if pl == nil {
		return nil, fmt.Errorf("%s results per asset reader returned a nil result with no error", platform)
	}
	return pl, nil
}

// GetCampaignAssetResults reads a Google Ads campaign's results per asset (#1034, C22).
//
// A pure read in both directions, like GetCampaignResultsByChannel: the platform is never
// written and the result is never persisted, so there is no If-Match, ETag or index event, and
// no feature flag.
func (s *BriefService) GetCampaignAssetResults(ctx context.Context, p *briefs.GetCampaignAssetResultsPayload) (*briefs.CampaignAssetResults, error) {
	days := defaultAssetResultsDays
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
		return nil, &briefs.BadRequestError{Code: "400", Message: assetResultsUnsupportedMessage}
	}
	pl, rerr := orch.ReadCampaignAssetResults(ctx, p.ProjectID, existing.Platform, existing, days)
	if rerr != nil {
		return nil, classifyAssetResultsError(ctx, p.ProjectID, p.BriefID, p.CampaignID, existing.Platform, rerr)
	}
	return assetResultsToAPI(pl), nil
}

// assetResultsToAPI converts the read to the wire shape. assets and missing_fields are always
// non-nil, so an empty read serialises as `[]`, never `null`. A field the view does not report is
// absent from the row, never zero or false.
func assetResultsToAPI(ar *model.CampaignAssetResults) *briefs.CampaignAssetResults {
	out := &briefs.CampaignAssetResults{
		CampaignID:         ar.CampaignID,
		PlatformCampaignID: ar.PlatformCampaignID,
		Platform:           string(ar.Platform),
		CampaignType:       ar.CampaignType,
		Source:             ar.Source,
		MissingFields:      append([]string{}, ar.MissingFields...),
		Days:               ar.Days,
		WindowStart:        ar.WindowStart.UTC().Format(time.DateOnly),
		WindowEnd:          ar.WindowEnd.UTC().Format(time.DateOnly),
		Currency:           optionalString(ar.Currency),
		ReadAt:             ar.ReadAt.UTC().Format(time.RFC3339),
		Assets:             make([]*briefs.AssetResultRow, 0, len(ar.Assets)),
		Truncated:          ar.Truncated,
	}
	for _, r := range ar.Assets {
		out.Assets = append(out.Assets, &briefs.AssetResultRow{
			AssetID:          r.AssetID,
			AssetType:        r.AssetType,
			FieldType:        r.FieldType,
			Text:             optionalString(r.Text),
			Name:             optionalString(r.Name),
			ImageURL:         optionalString(r.ImageURL),
			YoutubeVideoID:   optionalString(r.YouTubeVideoID),
			AdGroupID:        optionalString(r.AdGroupID),
			AdID:             optionalString(r.AdID),
			AssetGroupID:     optionalString(r.AssetGroupID),
			PerformanceLabel: optionalString(r.PerformanceLabel),
			PinnedField:      optionalString(r.PinnedField),
			Enabled:          r.Enabled,
			Status:           optionalString(r.Status),
			Impressions:      r.Impressions,
			Clicks:           r.Clicks,
			CostMicros:       r.CostMicros,
			Conversions:      r.Conversions,
		})
	}
	return out
}

// classifyAssetResultsError maps a read failure to the declared statuses. The arms and their order
// are classifyAdStrengthError's, whose comments give the reasons.
func classifyAssetResultsError(ctx context.Context, projectID, briefID, campaignID string, platform model.Provider, rerr error) error {
	logFields := []any{"project_id", projectID, "brief_id", briefID, "campaign_id", campaignID, "platform", platform}
	switch {
	case errors.Is(rerr, domain.ErrAssetResultsDisplay):
		return &briefs.BadRequestError{Code: "400", Message: "Google does not report results per asset for responsive display ads, so a Display campaign has none to read"}
	case errors.Is(rerr, domain.ErrAssetResultsUnsupported):
		return &briefs.BadRequestError{Code: "400", Message: assetResultsUnsupportedMessage}
	case errors.Is(rerr, ErrCampaignNotProvisioned):
		return &briefs.ConflictError{Code: "409", Message: "campaign is not fully provisioned — it has no platform campaign id yet"}
	case errors.Is(rerr, domain.ErrPlatformCampaignAbsent):
		slog.WarnContext(ctx, "results per asset read: google holds no live campaign with this id", logFields...)
		return &briefs.NotFoundError{Code: "404", Message: "Google holds no live campaign with this id — it may have been removed or deleted upstream"}
	case errors.Is(rerr, domain.ErrCampaignProvenanceUnknown):
		slog.WarnContext(ctx, "results per asset read blocked: campaign does not record which customer it was created under",
			append(logFields, "error", safeErrSummary(rerr))...)
		return &briefs.ConflictError{Code: "409", Message: "this campaign does not record which ad account it was created under, so its results per asset cannot be read safely — it must be re-dispatched first"}
	case errors.Is(rerr, ErrCampaignAccountMismatch), errors.Is(rerr, domain.ErrCampaignAccountMismatch):
		slog.WarnContext(ctx, "results per asset read blocked: campaign belongs to a different customer than the current connection",
			append(logFields, "error", safeErrSummary(rerr))...)
		return &briefs.ConflictError{Code: "409", Message: "the campaign belongs to a different ad account than this project's current connection — reconnect the original account to read its results per asset"}
	case errors.Is(rerr, domain.ErrSystemConnectionNotUsable):
		slog.ErrorContext(ctx, "the LF system connection is not usable; results per asset reads are failing for every project without its own connection",
			append(logFields, "reason", unusableConnectionReason(rerr))...)
		return &briefs.InternalServerError{Code: "500", Message: assetResultsReadFailed}
	case errors.Is(rerr, domain.ErrSystemConnectionMissing):
		slog.ErrorContext(ctx, "the LF system connection is not installed; results per asset reads are failing while force-system mode is on", logFields...)
		return &briefs.InternalServerError{Code: "500", Message: assetResultsReadFailed}
	case errors.Is(rerr, domain.ErrNotFound):
		return &briefs.NotFoundError{Code: "404", Message: "this project has no Google Ads connection; connect it before reading results per asset"}
	case errors.Is(rerr, domain.ErrCredentialDecryptionFailed):
		// No error text: the chain ends in the Encryptor's own error.
		slog.ErrorContext(ctx, "results per asset read blocked: stored credentials could not be decrypted",
			"project_id", credentialOwnerProject(rerr, projectID), "requested_by_project_id", projectID,
			"brief_id", briefID, "campaign_id", campaignID, "platform", platform)
		return &briefs.InternalServerError{Code: "500", Message: assetResultsReadFailed}
	case errors.Is(rerr, domain.ErrAccountNotSelected):
		slog.WarnContext(ctx, "results per asset read blocked: no ad account selected on the connection",
			append(logFields, "reason", unusableConnectionReason(rerr))...)
		return &briefs.ConflictError{Code: "409", Message: "this project's Google Ads connection has no ad account selected — save one before reading results per asset"}
	case errors.Is(rerr, domain.ErrConnectionNotUsable):
		slog.WarnContext(ctx, "results per asset read blocked: the connection is not usable",
			append(logFields, "reason", unusableConnectionReason(rerr))...)
		return &briefs.ConflictError{Code: "409", Message: "this project's Google Ads connection is not usable — reconnect it before reading results per asset"}
	default:
		slog.WarnContext(ctx, "results per asset read failed upstream", append(logFields, "error", safeErrSummary(rerr))...)
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: assetResultsReadFailed}
	}
}
