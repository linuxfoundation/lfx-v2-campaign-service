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

// ResultsByChannelReader is an OPTIONAL dispatcher capability (#1026, Google Ads only): read one
// campaign's delivery per Google network over the account monitor's trailing-days window.
// Type-asserted, so a dispatcher without it yields ErrResultsByChannelUnsupported → 400. campaign is
// the persisted row, so the adapter can enforce provenance and the account-identity invariant
// before the platform is contacted.
type ResultsByChannelReader interface {
	ReadResultsByChannel(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, days int) (*model.CampaignResultsByChannel, error)
}

// opReadResultsByChannel labels the read's upstream latency (recordUpstream).
const opReadResultsByChannel = "read_results_by_channel"

// resultsByChannelReadFailed is the one client message for every failure an operator cannot act on
// beyond a retry or a page to the platform team; the specifics go to the log only.
const resultsByChannelReadFailed = "the campaign's results by channel could not be read"

// defaultResultsByChannelDays is the window when the caller names none. The design declares no
// Default (it would make the generated client always send days=0), so the service applies it.
const defaultResultsByChannelDays = 30

// ReadCampaignResultsByChannel reads one campaign's results per network from its ad
// platform (#1026). ReadCampaignSearchTerms' twin: the same pre-platform guard, call timeout and
// nil-result guard. A pure read.
func (o *Orchestrator) ReadCampaignResultsByChannel(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, days int) (*model.CampaignResultsByChannel, error) {
	if campaign == nil || strings.TrimSpace(campaign.PlatformCampaignID) == "" {
		return nil, ErrCampaignNotProvisioned
	}
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", domain.ErrResultsByChannelUnsupported, platform)
	}
	reader, ok := d.(ResultsByChannelReader)
	if !ok {
		return nil, fmt.Errorf("%w: %s", domain.ErrResultsByChannelUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, metricsCallTimeout)
	defer cancel()
	start := time.Now()
	rbc, rerr := reader.ReadResultsByChannel(callCtx, projectID, platform, campaign, days)
	o.recordUpstream(ctx, platform, opReadResultsByChannel, start, rerr)
	if rerr != nil {
		return nil, rerr
	}
	if rbc == nil {
		return nil, fmt.Errorf("%s results by channel reader returned a nil result with no error", platform)
	}
	return rbc, nil
}

// GetCampaignResultsByChannel reads a Google Ads campaign's results per network
// (#1026, C12b).
//
// A pure read in both directions, like GetCampaignAdStrength: the platform is never written and
// the result is never persisted, so there is no If-Match, ETag or index event, and no feature flag.
func (s *BriefService) GetCampaignResultsByChannel(ctx context.Context, p *briefs.GetCampaignResultsByChannelPayload) (*briefs.CampaignResultsByChannel, error) {
	days := defaultResultsByChannelDays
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
		return nil, &briefs.BadRequestError{Code: "400", Message: "results by channel apply to Google Ads Performance Max and Demand Gen campaigns only"}
	}
	rbc, rerr := orch.ReadCampaignResultsByChannel(ctx, p.ProjectID, existing.Platform, existing, days)
	if rerr != nil {
		return nil, classifyResultsByChannelError(ctx, p.ProjectID, p.BriefID, p.CampaignID, existing.Platform, rerr)
	}
	return resultsByChannelToAPI(rbc), nil
}

// resultsByChannelToAPI converts the read to the wire shape. channels is always non-nil, so a
// campaign with nothing to report serialises as `[]`, never `null`.
func resultsByChannelToAPI(rbc *model.CampaignResultsByChannel) *briefs.CampaignResultsByChannel {
	out := &briefs.CampaignResultsByChannel{
		CampaignID:         rbc.CampaignID,
		PlatformCampaignID: rbc.PlatformCampaignID,
		Platform:           string(rbc.Platform),
		CampaignType:       rbc.CampaignType,
		Days:               rbc.Days,
		WindowStart:        rbc.WindowStart.UTC().Format(time.DateOnly),
		WindowEnd:          rbc.WindowEnd.UTC().Format(time.DateOnly),
		Currency:           optionalString(rbc.Currency),
		ReadAt:             rbc.ReadAt.UTC().Format(time.RFC3339),
		Channels:           make([]*briefs.ChannelResultRow, 0, len(rbc.Channels)),
	}
	for _, c := range rbc.Channels {
		out.Channels = append(out.Channels, &briefs.ChannelResultRow{
			Network:     c.Network,
			Label:       c.Label,
			Impressions: c.Impressions,
			Clicks:      c.Clicks,
			CostMicros:  c.CostMicros,
			Conversions: c.Conversions,
		})
	}
	return out
}

// classifyResultsByChannelError maps a read failure to the declared statuses. The arms and their order
// are classifyAdStrengthError's, whose comments give the reasons.
func classifyResultsByChannelError(ctx context.Context, projectID, briefID, campaignID string, platform model.Provider, rerr error) error {
	logFields := []any{"project_id", projectID, "brief_id", briefID, "campaign_id", campaignID, "platform", platform}
	switch {
	case errors.Is(rerr, domain.ErrResultsByChannelUnsupported):
		return &briefs.BadRequestError{Code: "400", Message: "results by channel apply to Google Ads Performance Max and Demand Gen campaigns only"}
	case errors.Is(rerr, ErrCampaignNotProvisioned):
		return &briefs.ConflictError{Code: "409", Message: "campaign is not fully provisioned — it has no platform campaign id yet"}
	case errors.Is(rerr, domain.ErrPlatformCampaignAbsent):
		slog.WarnContext(ctx, "results by channel read: google holds no live campaign with this id", logFields...)
		return &briefs.NotFoundError{Code: "404", Message: "Google holds no live campaign with this id — it may have been removed or deleted upstream"}
	case errors.Is(rerr, domain.ErrCampaignProvenanceUnknown):
		slog.WarnContext(ctx, "results by channel read blocked: campaign does not record which customer it was created under",
			append(logFields, "error", safeErrSummary(rerr))...)
		return &briefs.ConflictError{Code: "409", Message: "this campaign does not record which ad account it was created under, so its results by channel cannot be read safely — it must be re-dispatched first"}
	case errors.Is(rerr, ErrCampaignAccountMismatch), errors.Is(rerr, domain.ErrCampaignAccountMismatch):
		slog.WarnContext(ctx, "results by channel read blocked: campaign belongs to a different customer than the current connection",
			append(logFields, "error", safeErrSummary(rerr))...)
		return &briefs.ConflictError{Code: "409", Message: "the campaign belongs to a different ad account than this project's current connection — reconnect the original account to read its results by channel"}
	case errors.Is(rerr, domain.ErrSystemConnectionNotUsable):
		slog.ErrorContext(ctx, "the LF system connection is not usable; results by channel reads are failing for every project without its own connection",
			append(logFields, "reason", unusableConnectionReason(rerr))...)
		return &briefs.InternalServerError{Code: "500", Message: resultsByChannelReadFailed}
	case errors.Is(rerr, domain.ErrSystemConnectionMissing):
		slog.ErrorContext(ctx, "the LF system connection is not installed; results by channel reads are failing while force-system mode is on", logFields...)
		return &briefs.InternalServerError{Code: "500", Message: resultsByChannelReadFailed}
	case errors.Is(rerr, domain.ErrNotFound):
		return &briefs.NotFoundError{Code: "404", Message: "this project has no Google Ads connection; connect it before reading results by channel"}
	case errors.Is(rerr, domain.ErrCredentialDecryptionFailed):
		// No error text: the chain ends in the Encryptor's own error.
		slog.ErrorContext(ctx, "results by channel read blocked: stored credentials could not be decrypted",
			"project_id", credentialOwnerProject(rerr, projectID), "requested_by_project_id", projectID,
			"brief_id", briefID, "campaign_id", campaignID, "platform", platform)
		return &briefs.InternalServerError{Code: "500", Message: resultsByChannelReadFailed}
	case errors.Is(rerr, domain.ErrAccountNotSelected):
		slog.WarnContext(ctx, "results by channel read blocked: no ad account selected on the connection",
			append(logFields, "reason", unusableConnectionReason(rerr))...)
		return &briefs.ConflictError{Code: "409", Message: "this project's Google Ads connection has no ad account selected — save one before reading results by channel"}
	case errors.Is(rerr, domain.ErrConnectionNotUsable):
		slog.WarnContext(ctx, "results by channel read blocked: the connection is not usable",
			append(logFields, "reason", unusableConnectionReason(rerr))...)
		return &briefs.ConflictError{Code: "409", Message: "this project's Google Ads connection is not usable — reconnect it before reading results by channel"}
	default:
		slog.WarnContext(ctx, "results by channel read failed upstream", append(logFields, "error", safeErrSummary(rerr))...)
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: resultsByChannelReadFailed}
	}
}
