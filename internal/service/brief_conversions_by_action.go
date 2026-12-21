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

// ConversionsByActionReader is an OPTIONAL dispatcher capability (#952, Google Ads only): read one
// campaign's conversions per conversion action over the account monitor's trailing-days window.
// Type-asserted, so a dispatcher without it yields ErrConversionsByActionUnsupported → 400. campaign is
// the persisted row, so the adapter can enforce provenance and the account-identity invariant
// before the platform is contacted.
type ConversionsByActionReader interface {
	ReadConversionsByAction(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, days int) (*model.CampaignConversionsByAction, error)
}

// opReadConversionsByAction labels the read's upstream latency (recordUpstream).
const opReadConversionsByAction = "read_conversions_by_action"

// conversionsByActionReadFailed is the one client message for every failure an operator cannot act on
// beyond a retry or a page to the platform team; the specifics go to the log only.
const conversionsByActionReadFailed = "the campaign's conversions by action could not be read"

// defaultConversionsByActionDays is the window when the caller names none. The design declares no
// Default (it would make the generated client always send days=0), so the service applies it.
const defaultConversionsByActionDays = 30

// ReadCampaignConversionsByAction reads one campaign's conversions per conversion action from its ad
// platform (#952). ReadCampaignSearchTerms' twin: the same pre-platform guard, call timeout and
// nil-result guard. A pure read.
func (o *Orchestrator) ReadCampaignConversionsByAction(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, days int) (*model.CampaignConversionsByAction, error) {
	if campaign == nil || strings.TrimSpace(campaign.PlatformCampaignID) == "" {
		return nil, ErrCampaignNotProvisioned
	}
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", domain.ErrConversionsByActionUnsupported, platform)
	}
	reader, ok := d.(ConversionsByActionReader)
	if !ok {
		return nil, fmt.Errorf("%w: %s", domain.ErrConversionsByActionUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, metricsCallTimeout)
	defer cancel()
	start := time.Now()
	cba, rerr := reader.ReadConversionsByAction(callCtx, projectID, platform, campaign, days)
	o.recordUpstream(ctx, platform, opReadConversionsByAction, start, rerr)
	if rerr != nil {
		return nil, rerr
	}
	if cba == nil {
		return nil, fmt.Errorf("%s conversions by action reader returned a nil result with no error", platform)
	}
	return cba, nil
}

// GetCampaignConversionsByAction reads a Google Ads campaign's conversions per conversion action
// (#952, row G20).
//
// A pure read in both directions, like GetCampaignAdStrength: the platform is never written and
// the result is never persisted, so there is no If-Match, ETag or index event, and no feature flag.
func (s *BriefService) GetCampaignConversionsByAction(ctx context.Context, p *briefs.GetCampaignConversionsByActionPayload) (*briefs.CampaignConversionsByAction, error) {
	days := defaultConversionsByActionDays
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
		return nil, &briefs.BadRequestError{Code: "400", Message: "conversions by action apply to Google Ads campaigns only"}
	}
	cba, rerr := orch.ReadCampaignConversionsByAction(ctx, p.ProjectID, existing.Platform, existing, days)
	if rerr != nil {
		return nil, classifyConversionsByActionError(ctx, p.ProjectID, p.BriefID, p.CampaignID, existing.Platform, rerr)
	}
	return conversionsByActionToAPI(cba), nil
}

// conversionsByActionToAPI converts the read to the wire shape. actions is always non-nil, so a
// campaign with nothing to report serialises as `[]`, never `null`.
func conversionsByActionToAPI(cba *model.CampaignConversionsByAction) *briefs.CampaignConversionsByAction {
	out := &briefs.CampaignConversionsByAction{
		CampaignID:             cba.CampaignID,
		PlatformCampaignID:     cba.PlatformCampaignID,
		Platform:               string(cba.Platform),
		Days:                   cba.Days,
		WindowStart:            cba.WindowStart.UTC().Format(time.DateOnly),
		WindowEnd:              cba.WindowEnd.UTC().Format(time.DateOnly),
		Currency:               optionalString(cba.Currency),
		ReadAt:                 cba.ReadAt.UTC().Format(time.RFC3339),
		ViewThroughConversions: cba.ViewThroughConversions,
		Actions:                make([]*briefs.ConversionActionRow, 0, len(cba.Actions)),
		Truncated:              cba.Truncated,
	}
	for _, a := range cba.Actions {
		out.Actions = append(out.Actions, &briefs.ConversionActionRow{
			ConversionActionID:   a.ConversionActionID,
			ConversionActionName: optionalString(a.Name),
			Conversions:          a.Conversions,
			AllConversions:       a.AllConversions,
			ConversionsValue:     a.ConversionsValue,
		})
	}
	return out
}

// classifyConversionsByActionError maps a read failure to the declared statuses. The arms and their order
// are classifyAdStrengthError's, whose comments give the reasons.
func classifyConversionsByActionError(ctx context.Context, projectID, briefID, campaignID string, platform model.Provider, rerr error) error {
	logFields := []any{"project_id", projectID, "brief_id", briefID, "campaign_id", campaignID, "platform", platform}
	switch {
	case errors.Is(rerr, domain.ErrConversionsByActionUnsupported):
		return &briefs.BadRequestError{Code: "400", Message: "conversions by action are not supported for this campaign's platform"}
	case errors.Is(rerr, ErrCampaignNotProvisioned):
		return &briefs.ConflictError{Code: "409", Message: "campaign is not fully provisioned — it has no platform campaign id yet"}
	case errors.Is(rerr, domain.ErrPlatformCampaignAbsent):
		slog.WarnContext(ctx, "conversions by action read: google holds no live campaign with this id", logFields...)
		return &briefs.NotFoundError{Code: "404", Message: "Google holds no live campaign with this id — it may have been removed or deleted upstream"}
	case errors.Is(rerr, domain.ErrCampaignProvenanceUnknown):
		slog.WarnContext(ctx, "conversions by action read blocked: campaign does not record which customer it was created under",
			append(logFields, "error", safeErrSummary(rerr))...)
		return &briefs.ConflictError{Code: "409", Message: "this campaign does not record which ad account it was created under, so its conversions cannot be read safely — it must be re-dispatched first"}
	case errors.Is(rerr, ErrCampaignAccountMismatch), errors.Is(rerr, domain.ErrCampaignAccountMismatch):
		slog.WarnContext(ctx, "conversions by action read blocked: campaign belongs to a different customer than the current connection",
			append(logFields, "error", safeErrSummary(rerr))...)
		return &briefs.ConflictError{Code: "409", Message: "the campaign belongs to a different ad account than this project's current connection — reconnect the original account to read its conversions by action"}
	case errors.Is(rerr, domain.ErrSystemConnectionNotUsable):
		slog.ErrorContext(ctx, "the LF system connection is not usable; conversions by action reads are failing for every project without its own connection",
			append(logFields, "reason", unusableConnectionReason(rerr))...)
		return &briefs.InternalServerError{Code: "500", Message: conversionsByActionReadFailed}
	case errors.Is(rerr, domain.ErrSystemConnectionMissing):
		slog.ErrorContext(ctx, "the LF system connection is not installed; conversions by action reads are failing while force-system mode is on", logFields...)
		return &briefs.InternalServerError{Code: "500", Message: conversionsByActionReadFailed}
	case errors.Is(rerr, domain.ErrNotFound):
		return &briefs.NotFoundError{Code: "404", Message: "this project has no Google Ads connection; connect it before reading conversions by action"}
	case errors.Is(rerr, domain.ErrCredentialDecryptionFailed):
		// No error text: the chain ends in the Encryptor's own error.
		slog.ErrorContext(ctx, "conversions by action read blocked: stored credentials could not be decrypted",
			"project_id", credentialOwnerProject(rerr, projectID), "requested_by_project_id", projectID,
			"brief_id", briefID, "campaign_id", campaignID, "platform", platform)
		return &briefs.InternalServerError{Code: "500", Message: conversionsByActionReadFailed}
	case errors.Is(rerr, domain.ErrAccountNotSelected):
		slog.WarnContext(ctx, "conversions by action read blocked: no ad account selected on the connection",
			append(logFields, "reason", unusableConnectionReason(rerr))...)
		return &briefs.ConflictError{Code: "409", Message: "this project's Google Ads connection has no ad account selected — save one before reading conversions by action"}
	case errors.Is(rerr, domain.ErrConnectionNotUsable):
		slog.WarnContext(ctx, "conversions by action read blocked: the connection is not usable",
			append(logFields, "reason", unusableConnectionReason(rerr))...)
		return &briefs.ConflictError{Code: "409", Message: "this project's Google Ads connection is not usable — reconnect it before reading conversions by action"}
	default:
		slog.WarnContext(ctx, "conversions by action read failed upstream", append(logFields, "error", safeErrSummary(rerr))...)
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: conversionsByActionReadFailed}
	}
}
