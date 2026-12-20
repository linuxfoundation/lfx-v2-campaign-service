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

// ConversionPerformanceReader is an OPTIONAL dispatcher capability (#938, LinkedIn only): read a
// campaign's conversions per conversion rule over the account monitor's trailing-days window. Type-asserted,
// so a dispatcher without it yields ErrConversionPerformanceUnsupported → 400. campaign is the
// persisted row, so the adapter can enforce provenance and the account-identity invariant before
// the platform is contacted.
type ConversionPerformanceReader interface {
	ReadConversionPerformance(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, days int) (*model.CampaignConversionPerformance, error)
}

// opReadConversionPerformance labels the read's upstream latency (recordUpstream).
const opReadConversionPerformance = "read_conversion_performance"

// conversionPerformanceReadFailed is the one client message for every failure an operator cannot act
// on beyond a retry or a page to the platform team; the specifics go to the log only.
const conversionPerformanceReadFailed = "the campaign's conversion performance could not be read"

// defaultConversionPerformanceDays is the window when the caller names none. The design declares no
// Default (it would make the generated client always send days=0), so the service applies it.
const defaultConversionPerformanceDays = 30

// ReadCampaignConversionPerformance reads one campaign's per-conversion-rule results from its ad platform
// (#938). ReadCampaignCreativePerformance's twin: the same pre-platform guard, call timeout and nil-result
// guard. A pure read.
func (o *Orchestrator) ReadCampaignConversionPerformance(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, days int) (*model.CampaignConversionPerformance, error) {
	if campaign == nil || strings.TrimSpace(campaign.PlatformCampaignID) == "" {
		return nil, ErrCampaignNotProvisioned
	}
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", domain.ErrConversionPerformanceUnsupported, platform)
	}
	reader, ok := d.(ConversionPerformanceReader)
	if !ok {
		return nil, fmt.Errorf("%w: %s", domain.ErrConversionPerformanceUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, metricsCallTimeout)
	defer cancel()
	start := time.Now()
	perf, rerr := reader.ReadConversionPerformance(callCtx, projectID, platform, campaign, days)
	o.recordUpstream(ctx, platform, opReadConversionPerformance, start, rerr)
	if rerr != nil {
		return nil, rerr
	}
	if perf == nil {
		return nil, fmt.Errorf("%s conversion performance reader returned a nil result with no error", platform)
	}
	return perf, nil
}

// GetCampaignConversionPerformance reads a LinkedIn campaign's conversions per conversion rule (#938).
//
// A pure read in both directions, like GetCampaignCreativePerformance: the platform is never written and
// the result is never persisted, so there is no If-Match, ETag or index event, and no feature flag.
func (s *BriefService) GetCampaignConversionPerformance(ctx context.Context, p *briefs.GetCampaignConversionPerformancePayload) (*briefs.CampaignConversionPerformance, error) {
	days := defaultConversionPerformanceDays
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
	if existing.Platform != model.ProviderLinkedInAds {
		return nil, &briefs.BadRequestError{Code: "400", Message: "conversion performance applies to LinkedIn Ads campaigns only"}
	}
	perf, rerr := orch.ReadCampaignConversionPerformance(ctx, p.ProjectID, existing.Platform, existing, days)
	if rerr != nil {
		return nil, classifyConversionPerformanceError(ctx, p.ProjectID, p.BriefID, p.CampaignID, existing.Platform, rerr)
	}
	return conversionPerformanceToAPI(perf), nil
}

// conversionPerformanceToAPI converts the read to the wire shape. conversion_rules is always
// non-nil, so a campaign with nothing to report serialises as `[]`, never `null`.
func conversionPerformanceToAPI(perf *model.CampaignConversionPerformance) *briefs.CampaignConversionPerformance {
	out := &briefs.CampaignConversionPerformance{
		CampaignID:         perf.CampaignID,
		PlatformCampaignID: perf.PlatformCampaignID,
		Platform:           string(perf.Platform),
		Days:               perf.Days,
		WindowStart:        perf.WindowStart.UTC().Format(time.DateOnly),
		WindowEnd:          perf.WindowEnd.UTC().Format(time.DateOnly),
		Currency:           optionalString(perf.Currency),
		ReadAt:             perf.ReadAt.UTC().Format(time.RFC3339),
		ConversionRules:    make([]*briefs.ConversionRulePerformanceRow, 0, len(perf.Rules)),
	}
	for _, r := range perf.Rules {
		out.ConversionRules = append(out.ConversionRules, &briefs.ConversionRulePerformanceRow{
			RuleID:               r.RuleID,
			RuleName:             optionalString(r.RuleName),
			Conversions:          copyInt64(r.Conversions),
			PostClickConversions: copyInt64(r.PostClickConversions),
			PostViewConversions:  copyInt64(r.PostViewConversions),
			ConversionValue:      copyFloat64(r.Value),
		})
	}
	return out
}

// classifyConversionPerformanceError maps a read failure to the declared statuses. The arms and their
// order are classifyAdStrengthError's, whose comments give the reasons, with the LinkedIn wording.
func classifyConversionPerformanceError(ctx context.Context, projectID, briefID, campaignID string, platform model.Provider, rerr error) error {
	logFields := []any{"project_id", projectID, "brief_id", briefID, "campaign_id", campaignID, "platform", platform}
	switch {
	case errors.Is(rerr, domain.ErrConversionPerformanceUnsupported):
		return &briefs.BadRequestError{Code: "400", Message: "conversion performance is not supported for this campaign's platform"}
	case errors.Is(rerr, ErrCampaignNotProvisioned):
		return &briefs.ConflictError{Code: "409", Message: "campaign is not fully provisioned — it has no platform campaign id yet"}
	case errors.Is(rerr, domain.ErrCampaignUpstreamIdentityMismatch):
		slog.WarnContext(ctx, "conversion performance read blocked: the row's platform campaign id cannot address LinkedIn",
			append(logFields, "error", safeErrSummary(rerr))...)
		return &briefs.ConflictError{Code: "409", Message: "this campaign's recorded LinkedIn id is not one LinkedIn can be asked about — it must be re-dispatched first"}
	case errors.Is(rerr, domain.ErrCampaignProvenanceUnknown):
		slog.WarnContext(ctx, "conversion performance read blocked: campaign does not record which ad account it was created under",
			append(logFields, "error", safeErrSummary(rerr))...)
		return &briefs.ConflictError{Code: "409", Message: "this campaign does not record which ad account it was created under, so its conversion performance cannot be read safely — it must be re-dispatched first"}
	case errors.Is(rerr, ErrCampaignAccountMismatch), errors.Is(rerr, domain.ErrCampaignAccountMismatch):
		slog.WarnContext(ctx, "conversion performance read blocked: campaign belongs to a different ad account than the current connection",
			append(logFields, "error", safeErrSummary(rerr))...)
		return &briefs.ConflictError{Code: "409", Message: "the campaign belongs to a different ad account than this project's current connection — reconnect the original account to read its conversion performance"}
	case errors.Is(rerr, domain.ErrSystemConnectionNotUsable):
		slog.ErrorContext(ctx, "the LF system connection is not usable; conversion performance reads are failing for every project without its own connection",
			append(logFields, "reason", unusableConnectionReason(rerr))...)
		return &briefs.InternalServerError{Code: "500", Message: conversionPerformanceReadFailed}
	case errors.Is(rerr, domain.ErrSystemConnectionMissing):
		slog.ErrorContext(ctx, "the LF system connection is not installed; conversion performance reads are failing while force-system mode is on", logFields...)
		return &briefs.InternalServerError{Code: "500", Message: conversionPerformanceReadFailed}
	case errors.Is(rerr, domain.ErrNotFound):
		return &briefs.NotFoundError{Code: "404", Message: "this project has no LinkedIn Ads connection; connect it before reading conversion performance"}
	case errors.Is(rerr, domain.ErrCredentialDecryptionFailed):
		// No error text: the chain ends in the Encryptor's own error.
		slog.ErrorContext(ctx, "conversion performance read blocked: stored credentials could not be decrypted",
			"project_id", credentialOwnerProject(rerr, projectID), "requested_by_project_id", projectID,
			"brief_id", briefID, "campaign_id", campaignID, "platform", platform)
		return &briefs.InternalServerError{Code: "500", Message: conversionPerformanceReadFailed}
	case errors.Is(rerr, domain.ErrAccountNotSelected):
		slog.WarnContext(ctx, "conversion performance read blocked: no ad account selected on the connection",
			append(logFields, "reason", unusableConnectionReason(rerr))...)
		return &briefs.ConflictError{Code: "409", Message: "this project's LinkedIn Ads connection has no ad account selected — save one before reading conversion performance"}
	case errors.Is(rerr, domain.ErrConnectionNotUsable):
		slog.WarnContext(ctx, "conversion performance read blocked: the connection is not usable",
			append(logFields, "reason", unusableConnectionReason(rerr))...)
		return &briefs.ConflictError{Code: "409", Message: "this project's LinkedIn Ads connection is not usable — reconnect it before reading conversion performance"}
	default:
		slog.WarnContext(ctx, "conversion performance read failed upstream", append(logFields, "error", safeErrSummary(rerr))...)
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: conversionPerformanceReadFailed}
	}
}
