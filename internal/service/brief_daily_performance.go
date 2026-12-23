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

// DailyPerformanceReader is an OPTIONAL dispatcher capability (LinkedIn #984, Meta #1009): read a
// campaign's delivery per day over a ReadWindow (trailing days or a custom range). Type-asserted,
// so a dispatcher without it yields ErrDailyPerformanceUnsupported → 400. campaign is the
// persisted row, so the adapter can enforce provenance and the account-identity invariant before
// the platform is contacted.
type DailyPerformanceReader interface {
	ReadDailyPerformance(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, window model.ReadWindow) (*model.CampaignDailyPerformance, error)
}

// opReadDailyPerformance labels the read's upstream latency (recordUpstream).
const opReadDailyPerformance = "read_daily_performance"

// dailyPerformanceReadFailed is the one client message for every failure an operator cannot act
// on beyond a retry or a page to the platform team; the specifics go to the log only.
const dailyPerformanceReadFailed = "the campaign's daily performance could not be read"

// defaultDailyPerformanceDays is the window when the caller names none. The design declares no
// Default (it would make the generated client always send days=0), so the service applies it.
const defaultDailyPerformanceDays = 30

// ReadCampaignDailyPerformance reads one campaign's delivery per day from its ad platform
// (#984). ReadCampaignCreativePerformance's twin: the same pre-platform guard, call timeout and nil-result
// guard. A pure read.
func (o *Orchestrator) ReadCampaignDailyPerformance(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, window model.ReadWindow) (*model.CampaignDailyPerformance, error) {
	if campaign == nil || strings.TrimSpace(campaign.PlatformCampaignID) == "" {
		return nil, ErrCampaignNotProvisioned
	}
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", domain.ErrDailyPerformanceUnsupported, platform)
	}
	reader, ok := d.(DailyPerformanceReader)
	if !ok {
		return nil, fmt.Errorf("%w: %s", domain.ErrDailyPerformanceUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, metricsCallTimeout)
	defer cancel()
	start := time.Now()
	perf, rerr := reader.ReadDailyPerformance(callCtx, projectID, platform, campaign, window)
	o.recordUpstream(ctx, platform, opReadDailyPerformance, start, rerr)
	if rerr != nil {
		return nil, rerr
	}
	if perf == nil {
		return nil, fmt.Errorf("%s daily performance reader returned a nil result with no error", platform)
	}
	return perf, nil
}

// dailyPerformancePlatform is what differs per platform that serves the daily read: its custom range
// rules and its name in messages.
type dailyPerformancePlatform struct {
	name  string
	rules readRangeRules
}

var dailyPerformancePlatforms = map[model.Provider]dailyPerformancePlatform{
	model.ProviderLinkedInAds: {name: "LinkedIn", rules: linkedInReadRange},
	model.ProviderMetaAds:     {name: "Meta", rules: metaReadRange},
}

// GetCampaignDailyPerformance reads a LinkedIn or Meta campaign's delivery per day (#984, #1009), the
// daily trend. The window is validated once the campaign's platform is known, because how far back a
// range may start is the platform's rule.
//
// A pure read in both directions, like GetCampaignCreativePerformance: the platform is never written and
// the result is never persisted, so there is no If-Match, ETag or index event, and no feature flag.
func (s *BriefService) GetCampaignDailyPerformance(ctx context.Context, p *briefs.GetCampaignDailyPerformancePayload) (*briefs.CampaignDailyPerformance, error) {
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
	served, ok := dailyPerformancePlatforms[existing.Platform]
	if !ok {
		return nil, &briefs.BadRequestError{Code: "400", Message: "daily performance applies to LinkedIn Ads and Meta Ads campaigns only"}
	}
	window, werr := resolveReadWindow(p.Days, p.StartDate, p.EndDate, defaultDailyPerformanceDays, s.now(), served.rules)
	if werr != nil {
		return nil, werr
	}
	perf, rerr := orch.ReadCampaignDailyPerformance(ctx, p.ProjectID, existing.Platform, existing, window)
	if rerr != nil {
		return nil, classifyDailyPerformanceError(ctx, p.ProjectID, p.BriefID, p.CampaignID, existing.Platform, rerr)
	}
	return dailyPerformanceToAPI(perf), nil
}

// dailyPerformanceToAPI converts the read to the wire shape. daily is always non-nil, so a campaign
// that delivered nothing serialises as `[]`, never `null`.
func dailyPerformanceToAPI(perf *model.CampaignDailyPerformance) *briefs.CampaignDailyPerformance {
	out := &briefs.CampaignDailyPerformance{
		CampaignID:         perf.CampaignID,
		PlatformCampaignID: perf.PlatformCampaignID,
		Platform:           string(perf.Platform),
		Days:               perf.Days,
		WindowStart:        perf.WindowStart.UTC().Format(time.DateOnly),
		WindowEnd:          perf.WindowEnd.UTC().Format(time.DateOnly),
		Currency:           optionalString(perf.Currency),
		ReadAt:             perf.ReadAt.UTC().Format(time.RFC3339),
		Daily:              make([]*briefs.DailyPerformanceRow, 0, len(perf.Daily)),
	}
	for _, d := range perf.Daily {
		row := &briefs.DailyPerformanceRow{
			Date:          d.Date.UTC().Format(time.DateOnly),
			Impressions:   d.Impressions,
			Clicks:        d.Clicks,
			Conversions:   copyInt64(d.Conversions),
			Leads:         copyInt64(d.Leads),
			LeadFormOpens: copyInt64(d.LeadFormOpens),
		}
		if d.Impressions > 0 {
			row.Ctr = float64(d.Clicks) / float64(d.Impressions) * 100
		}
		if d.SpendMeasured {
			spend := d.Spend
			row.Spend = &spend
		}
		out.Daily = append(out.Daily, row)
	}
	return out
}

// classifyDailyPerformanceError maps a read failure to the declared statuses. The arms and their
// order are classifyAdStrengthError's, whose comments give the reasons, with the platform's name.
func classifyDailyPerformanceError(ctx context.Context, projectID, briefID, campaignID string, platform model.Provider, rerr error) error {
	logFields := []any{"project_id", projectID, "brief_id", briefID, "campaign_id", campaignID, "platform", platform}
	name := dailyPerformancePlatforms[platform].name
	switch {
	case errors.Is(rerr, domain.ErrDailyPerformanceUnsupported):
		return &briefs.BadRequestError{Code: "400", Message: "daily performance is not supported for this campaign's platform"}
	case errors.Is(rerr, ErrCampaignNotProvisioned):
		return &briefs.ConflictError{Code: "409", Message: "campaign is not fully provisioned — it has no platform campaign id yet"}
	case errors.Is(rerr, domain.ErrCampaignUpstreamIdentityMismatch):
		slog.WarnContext(ctx, "daily performance read blocked: the row's platform campaign id is unusable or is under another ad account upstream",
			append(logFields, "error", safeErrSummary(rerr))...)
		return &briefs.ConflictError{Code: "409", Message: "this campaign's recorded " + name + " id is not one " + name + " can be asked about under its recorded ad account — it must be re-dispatched first"}
	case errors.Is(rerr, domain.ErrCampaignProvenanceUnknown):
		slog.WarnContext(ctx, "daily performance read blocked: campaign does not record which ad account it was created under",
			append(logFields, "error", safeErrSummary(rerr))...)
		return &briefs.ConflictError{Code: "409", Message: "this campaign does not record which ad account it was created under, so its daily performance cannot be read safely — it must be re-dispatched first"}
	case errors.Is(rerr, ErrCampaignAccountMismatch), errors.Is(rerr, domain.ErrCampaignAccountMismatch):
		slog.WarnContext(ctx, "daily performance read blocked: campaign belongs to a different ad account than the current connection",
			append(logFields, "error", safeErrSummary(rerr))...)
		return &briefs.ConflictError{Code: "409", Message: "the campaign belongs to a different ad account than this project's current connection — reconnect the original account to read its daily performance"}
	case errors.Is(rerr, domain.ErrSystemConnectionNotUsable):
		slog.ErrorContext(ctx, "the LF system connection is not usable; daily performance reads are failing for every project without its own connection",
			append(logFields, "reason", unusableConnectionReason(rerr))...)
		return &briefs.InternalServerError{Code: "500", Message: dailyPerformanceReadFailed}
	case errors.Is(rerr, domain.ErrSystemConnectionMissing):
		slog.ErrorContext(ctx, "the LF system connection is not installed; daily performance reads are failing while force-system mode is on", logFields...)
		return &briefs.InternalServerError{Code: "500", Message: dailyPerformanceReadFailed}
	case errors.Is(rerr, domain.ErrNotFound):
		return &briefs.NotFoundError{Code: "404", Message: "this project has no " + name + " Ads connection; connect it before reading daily performance"}
	case errors.Is(rerr, domain.ErrCredentialDecryptionFailed):
		// No error text: the chain ends in the Encryptor's own error.
		slog.ErrorContext(ctx, "daily performance read blocked: stored credentials could not be decrypted",
			"project_id", credentialOwnerProject(rerr, projectID), "requested_by_project_id", projectID,
			"brief_id", briefID, "campaign_id", campaignID, "platform", platform)
		return &briefs.InternalServerError{Code: "500", Message: dailyPerformanceReadFailed}
	case errors.Is(rerr, domain.ErrAccountNotSelected):
		slog.WarnContext(ctx, "daily performance read blocked: no ad account selected on the connection",
			append(logFields, "reason", unusableConnectionReason(rerr))...)
		return &briefs.ConflictError{Code: "409", Message: "this project's " + name + " Ads connection has no ad account selected — save one before reading daily performance"}
	case errors.Is(rerr, domain.ErrConnectionNotUsable):
		slog.WarnContext(ctx, "daily performance read blocked: the connection is not usable",
			append(logFields, "reason", unusableConnectionReason(rerr))...)
		return &briefs.ConflictError{Code: "409", Message: "this project's " + name + " Ads connection is not usable — reconnect it before reading daily performance"}
	default:
		slog.WarnContext(ctx, "daily performance read failed upstream", append(logFields, "error", safeErrSummary(rerr))...)
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: dailyPerformanceReadFailed}
	}
}
