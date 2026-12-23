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

// CreativePerformanceReader is an OPTIONAL dispatcher capability (#917, LinkedIn only): read a
// campaign's delivery per creative over the account monitor's trailing-days window. Type-asserted,
// so a dispatcher without it yields ErrCreativePerformanceUnsupported → 400. campaign is the
// persisted row, so the adapter can enforce provenance and the account-identity invariant before
// the platform is contacted.
type CreativePerformanceReader interface {
	ReadCreativePerformance(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, window model.ReadWindow) (*model.CampaignCreativePerformance, error)
}

// opReadCreativePerformance labels the read's upstream latency (recordUpstream).
const opReadCreativePerformance = "read_creative_performance"

// creativePerformanceReadFailed is the one client message for every failure an operator cannot act
// on beyond a retry or a page to the platform team; the specifics go to the log only.
const creativePerformanceReadFailed = "the campaign's creative performance could not be read"

// defaultCreativePerformanceDays is the window when the caller names none. The design declares no
// Default (it would make the generated client always send days=0), so the service applies it.
const defaultCreativePerformanceDays = 30

// ReadCampaignCreativePerformance reads one campaign's per-creative delivery from its ad platform
// (#917). ReadCampaignAdStrength's twin: the same pre-platform guard, call timeout and nil-result
// guard. A pure read.
func (o *Orchestrator) ReadCampaignCreativePerformance(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, window model.ReadWindow) (*model.CampaignCreativePerformance, error) {
	if campaign == nil || strings.TrimSpace(campaign.PlatformCampaignID) == "" {
		return nil, ErrCampaignNotProvisioned
	}
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", domain.ErrCreativePerformanceUnsupported, platform)
	}
	reader, ok := d.(CreativePerformanceReader)
	if !ok {
		return nil, fmt.Errorf("%w: %s", domain.ErrCreativePerformanceUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, metricsCallTimeout)
	defer cancel()
	start := time.Now()
	perf, rerr := reader.ReadCreativePerformance(callCtx, projectID, platform, campaign, window)
	o.recordUpstream(ctx, platform, opReadCreativePerformance, start, rerr)
	if rerr != nil {
		return nil, rerr
	}
	if perf == nil {
		return nil, fmt.Errorf("%s creative performance reader returned a nil result with no error", platform)
	}
	return perf, nil
}

// GetCampaignCreativePerformance reads a LinkedIn campaign's delivery per creative (#917).
//
// A pure read in both directions, like GetCampaignAdStrength: the platform is never written and
// the result is never persisted, so there is no If-Match, ETag or index event, and no feature flag.
func (s *BriefService) GetCampaignCreativePerformance(ctx context.Context, p *briefs.GetCampaignCreativePerformancePayload) (*briefs.CampaignCreativePerformance, error) {
	window, werr := resolveLinkedInReadWindow(p.Days, p.StartDate, p.EndDate, defaultCreativePerformanceDays, s.now())
	if werr != nil {
		return nil, werr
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
	if existing.Platform != model.ProviderLinkedInAds {
		return nil, &briefs.BadRequestError{Code: "400", Message: "creative performance applies to LinkedIn Ads campaigns only"}
	}
	perf, rerr := orch.ReadCampaignCreativePerformance(ctx, p.ProjectID, existing.Platform, existing, window)
	if rerr != nil {
		return nil, classifyCreativePerformanceError(ctx, p.ProjectID, p.BriefID, p.CampaignID, existing.Platform, rerr)
	}
	return creativePerformanceToAPI(perf), nil
}

// creativePerformanceToAPI converts the read to the wire shape. creatives is always non-nil, so a
// campaign that delivered nothing serialises as `[]`, never `null`.
func creativePerformanceToAPI(perf *model.CampaignCreativePerformance) *briefs.CampaignCreativePerformance {
	out := &briefs.CampaignCreativePerformance{
		CampaignID:         perf.CampaignID,
		PlatformCampaignID: perf.PlatformCampaignID,
		Platform:           string(perf.Platform),
		Days:               perf.Days,
		WindowStart:        perf.WindowStart.UTC().Format(time.DateOnly),
		WindowEnd:          perf.WindowEnd.UTC().Format(time.DateOnly),
		Currency:           optionalString(perf.Currency),
		ReadAt:             perf.ReadAt.UTC().Format(time.RFC3339),
		Creatives:          make([]*briefs.CreativePerformanceRow, 0, len(perf.Creatives)),
	}
	for _, c := range perf.Creatives {
		row := &briefs.CreativePerformanceRow{
			CreativeID:    c.CreativeID,
			Impressions:   c.Impressions,
			Clicks:        c.Clicks,
			Conversions:   copyInt64(c.Conversions),
			Leads:         copyInt64(c.Leads),
			LeadFormOpens: copyInt64(c.LeadFormOpens),
			Engagement:    engagementToAPI(c.Engagement),
		}
		if c.Impressions > 0 {
			row.Ctr = float64(c.Clicks) / float64(c.Impressions) * 100
		}
		if c.SpendMeasured {
			spend := c.Spend
			row.Spend = &spend
		}
		out.Creatives = append(out.Creatives, row)
	}
	return out
}

// engagementToAPI converts a creative's engagement (#931), nil when nothing was measured.
func engagementToAPI(e *model.LinkedInEngagement) *briefs.LinkedinEngagement {
	if e.IsZero() {
		return nil
	}
	return &briefs.LinkedinEngagement{
		VideoViews:                       copyInt64(e.VideoViews),
		VideoCompletions:                 copyInt64(e.VideoCompletions),
		LandingPageClicks:                copyInt64(e.LandingPageClicks),
		TotalEngagements:                 copyInt64(e.TotalEngagements),
		DocumentFirstQuartileCompletions: copyInt64(e.DocumentFirstQuartileCompletions),
		DocumentCompletions:              copyInt64(e.DocumentCompletions),
		Reach:                            copyInt64(e.Reach),
		Frequency:                        copyFloat64(e.Frequency),
		MemberFollows:                    copyInt64(e.MemberFollows),
		MemberProfileClicks:              copyInt64(e.MemberProfileClicks),
	}
}

// copyFloat64 returns a copy of f, nil when f is nil.
func copyFloat64(f *float64) *float64 {
	if f == nil {
		return nil
	}
	v := *f
	return &v
}

// copyInt64 returns a copy of n, nil when n is nil, so the wire value never aliases the model's.
func copyInt64(n *int64) *int64 {
	if n == nil {
		return nil
	}
	v := *n
	return &v
}

// classifyCreativePerformanceError maps a read failure to the declared statuses. The arms and their
// order are classifyAdStrengthError's, whose comments give the reasons, with the LinkedIn wording.
func classifyCreativePerformanceError(ctx context.Context, projectID, briefID, campaignID string, platform model.Provider, rerr error) error {
	logFields := []any{"project_id", projectID, "brief_id", briefID, "campaign_id", campaignID, "platform", platform}
	switch {
	case errors.Is(rerr, domain.ErrCreativePerformanceUnsupported):
		return &briefs.BadRequestError{Code: "400", Message: "creative performance is not supported for this campaign's platform"}
	case errors.Is(rerr, ErrCampaignNotProvisioned):
		return &briefs.ConflictError{Code: "409", Message: "campaign is not fully provisioned — it has no platform campaign id yet"}
	case errors.Is(rerr, domain.ErrCampaignUpstreamIdentityMismatch):
		slog.WarnContext(ctx, "creative performance read blocked: the row's platform campaign id cannot address LinkedIn",
			append(logFields, "error", safeErrSummary(rerr))...)
		return &briefs.ConflictError{Code: "409", Message: "this campaign's recorded LinkedIn id is not one LinkedIn can be asked about — it must be re-dispatched first"}
	case errors.Is(rerr, domain.ErrCampaignProvenanceUnknown):
		slog.WarnContext(ctx, "creative performance read blocked: campaign does not record which ad account it was created under",
			append(logFields, "error", safeErrSummary(rerr))...)
		return &briefs.ConflictError{Code: "409", Message: "this campaign does not record which ad account it was created under, so its creative performance cannot be read safely — it must be re-dispatched first"}
	case errors.Is(rerr, ErrCampaignAccountMismatch), errors.Is(rerr, domain.ErrCampaignAccountMismatch):
		slog.WarnContext(ctx, "creative performance read blocked: campaign belongs to a different ad account than the current connection",
			append(logFields, "error", safeErrSummary(rerr))...)
		return &briefs.ConflictError{Code: "409", Message: "the campaign belongs to a different ad account than this project's current connection — reconnect the original account to read its creative performance"}
	case errors.Is(rerr, domain.ErrSystemConnectionNotUsable):
		slog.ErrorContext(ctx, "the LF system connection is not usable; creative performance reads are failing for every project without its own connection",
			append(logFields, "reason", unusableConnectionReason(rerr))...)
		return &briefs.InternalServerError{Code: "500", Message: creativePerformanceReadFailed}
	case errors.Is(rerr, domain.ErrSystemConnectionMissing):
		slog.ErrorContext(ctx, "the LF system connection is not installed; creative performance reads are failing while force-system mode is on", logFields...)
		return &briefs.InternalServerError{Code: "500", Message: creativePerformanceReadFailed}
	case errors.Is(rerr, domain.ErrNotFound):
		return &briefs.NotFoundError{Code: "404", Message: "this project has no LinkedIn Ads connection; connect it before reading creative performance"}
	case errors.Is(rerr, domain.ErrCredentialDecryptionFailed):
		// No error text: the chain ends in the Encryptor's own error.
		slog.ErrorContext(ctx, "creative performance read blocked: stored credentials could not be decrypted",
			"project_id", credentialOwnerProject(rerr, projectID), "requested_by_project_id", projectID,
			"brief_id", briefID, "campaign_id", campaignID, "platform", platform)
		return &briefs.InternalServerError{Code: "500", Message: creativePerformanceReadFailed}
	case errors.Is(rerr, domain.ErrAccountNotSelected):
		slog.WarnContext(ctx, "creative performance read blocked: no ad account selected on the connection",
			append(logFields, "reason", unusableConnectionReason(rerr))...)
		return &briefs.ConflictError{Code: "409", Message: "this project's LinkedIn Ads connection has no ad account selected — save one before reading creative performance"}
	case errors.Is(rerr, domain.ErrConnectionNotUsable):
		slog.WarnContext(ctx, "creative performance read blocked: the connection is not usable",
			append(logFields, "reason", unusableConnectionReason(rerr))...)
		return &briefs.ConflictError{Code: "409", Message: "this project's LinkedIn Ads connection is not usable — reconnect it before reading creative performance"}
	default:
		slog.WarnContext(ctx, "creative performance read failed upstream", append(logFields, "error", safeErrSummary(rerr))...)
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: creativePerformanceReadFailed}
	}
}
