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

// SearchTermsReader is an OPTIONAL dispatcher capability (#935, Google Ads only): read the search
// terms that triggered one campaign's ads over the account monitor's trailing-days window.
// Type-asserted, so a dispatcher without it yields ErrSearchTermsUnsupported → 400. campaign is
// the persisted row, so the adapter can enforce provenance and the account-identity invariant
// before the platform is contacted.
type SearchTermsReader interface {
	ReadSearchTerms(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, days int) (*model.CampaignSearchTerms, error)
}

// opReadSearchTerms labels the read's upstream latency (recordUpstream).
const opReadSearchTerms = "read_search_terms"

// searchTermsReadFailed is the one client message for every failure an operator cannot act on
// beyond a retry or a page to the platform team; the specifics go to the log only.
const searchTermsReadFailed = "the campaign's search terms could not be read"

// defaultSearchTermsDays is the window when the caller names none. The design declares no
// Default (it would make the generated client always send days=0), so the service applies it.
const defaultSearchTermsDays = 30

// ReadCampaignSearchTerms reads one campaign's search terms from its ad platform (#935).
// ReadCampaignCreativePerformance's twin: the same pre-platform guard, call timeout and
// nil-result guard. A pure read.
func (o *Orchestrator) ReadCampaignSearchTerms(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, days int) (*model.CampaignSearchTerms, error) {
	if campaign == nil || strings.TrimSpace(campaign.PlatformCampaignID) == "" {
		return nil, ErrCampaignNotProvisioned
	}
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", domain.ErrSearchTermsUnsupported, platform)
	}
	reader, ok := d.(SearchTermsReader)
	if !ok {
		return nil, fmt.Errorf("%w: %s", domain.ErrSearchTermsUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, metricsCallTimeout)
	defer cancel()
	start := time.Now()
	st, rerr := reader.ReadSearchTerms(callCtx, projectID, platform, campaign, days)
	o.recordUpstream(ctx, platform, opReadSearchTerms, start, rerr)
	if rerr != nil {
		return nil, rerr
	}
	if st == nil {
		return nil, fmt.Errorf("%s search terms reader returned a nil result with no error", platform)
	}
	return st, nil
}

// GetCampaignSearchTerms reads a Google Ads campaign's search terms (#935, row G21).
//
// A pure read in both directions, like GetCampaignAdStrength: the platform is never written and
// the result is never persisted, so there is no If-Match, ETag or index event, and no feature flag.
func (s *BriefService) GetCampaignSearchTerms(ctx context.Context, p *briefs.GetCampaignSearchTermsPayload) (*briefs.CampaignSearchTerms, error) {
	days := defaultSearchTermsDays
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
		return nil, &briefs.BadRequestError{Code: "400", Message: "search terms apply to Google Ads campaigns only"}
	}
	st, rerr := orch.ReadCampaignSearchTerms(ctx, p.ProjectID, existing.Platform, existing, days)
	if rerr != nil {
		return nil, classifySearchTermsError(ctx, p.ProjectID, p.BriefID, p.CampaignID, existing.Platform, rerr)
	}
	return searchTermsToAPI(st), nil
}

// searchTermsToAPI converts the read to the wire shape. terms is always non-nil, so a campaign
// with no search terms serialises as `[]`, never `null`.
func searchTermsToAPI(st *model.CampaignSearchTerms) *briefs.CampaignSearchTerms {
	out := &briefs.CampaignSearchTerms{
		CampaignID:         st.CampaignID,
		PlatformCampaignID: st.PlatformCampaignID,
		Platform:           string(st.Platform),
		Days:               st.Days,
		WindowStart:        st.WindowStart.UTC().Format(time.DateOnly),
		WindowEnd:          st.WindowEnd.UTC().Format(time.DateOnly),
		Currency:           optionalString(st.Currency),
		ReadAt:             st.ReadAt.UTC().Format(time.RFC3339),
		Source:             st.Source,
		MissingFields:      append([]string{}, st.MissingFields...),
		Terms:              make([]*briefs.SearchTermRow, 0, len(st.Terms)),
		Truncated:          st.Truncated,
	}
	for _, t := range st.Terms {
		row := &briefs.SearchTermRow{
			SearchTerm:  t.SearchTerm,
			AdGroupID:   optionalString(t.AdGroupID),
			Impressions: t.Impressions,
			Clicks:      t.Clicks,
			CostMicros:  t.CostMicros,
			Conversions: t.Conversions,
		}
		// No status means the view does not report one (Performance Max, #1022): the status and
		// the flags derived from it are absent, never UNKNOWN or false.
		if t.Status != "" {
			status, added, excluded := t.Status, t.Added, t.Excluded
			row.Status, row.Added, row.Excluded = &status, &added, &excluded
		}
		out.Terms = append(out.Terms, row)
	}
	return out
}

// classifySearchTermsError maps a read failure to the declared statuses. The arms and their order
// are classifyAdStrengthError's, whose comments give the reasons.
func classifySearchTermsError(ctx context.Context, projectID, briefID, campaignID string, platform model.Provider, rerr error) error {
	logFields := []any{"project_id", projectID, "brief_id", briefID, "campaign_id", campaignID, "platform", platform}
	switch {
	case errors.Is(rerr, domain.ErrSearchTermsUnsupported):
		return &briefs.BadRequestError{Code: "400", Message: "search terms are not supported for this campaign's platform"}
	case errors.Is(rerr, ErrCampaignNotProvisioned):
		return &briefs.ConflictError{Code: "409", Message: "campaign is not fully provisioned — it has no platform campaign id yet"}
	case errors.Is(rerr, domain.ErrPlatformCampaignAbsent):
		slog.WarnContext(ctx, "search terms read: google holds no live campaign with this id", logFields...)
		return &briefs.NotFoundError{Code: "404", Message: "Google holds no live campaign with this id — it may have been removed or deleted upstream"}
	case errors.Is(rerr, domain.ErrCampaignProvenanceUnknown):
		slog.WarnContext(ctx, "search terms read blocked: campaign does not record which customer it was created under",
			append(logFields, "error", safeErrSummary(rerr))...)
		return &briefs.ConflictError{Code: "409", Message: "this campaign does not record which ad account it was created under, so its search terms cannot be read safely — it must be re-dispatched first"}
	case errors.Is(rerr, ErrCampaignAccountMismatch), errors.Is(rerr, domain.ErrCampaignAccountMismatch):
		slog.WarnContext(ctx, "search terms read blocked: campaign belongs to a different customer than the current connection",
			append(logFields, "error", safeErrSummary(rerr))...)
		return &briefs.ConflictError{Code: "409", Message: "the campaign belongs to a different ad account than this project's current connection — reconnect the original account to read its search terms"}
	case errors.Is(rerr, domain.ErrSystemConnectionNotUsable):
		slog.ErrorContext(ctx, "the LF system connection is not usable; search terms reads are failing for every project without its own connection",
			append(logFields, "reason", unusableConnectionReason(rerr))...)
		return &briefs.InternalServerError{Code: "500", Message: searchTermsReadFailed}
	case errors.Is(rerr, domain.ErrSystemConnectionMissing):
		slog.ErrorContext(ctx, "the LF system connection is not installed; search terms reads are failing while force-system mode is on", logFields...)
		return &briefs.InternalServerError{Code: "500", Message: searchTermsReadFailed}
	case errors.Is(rerr, domain.ErrNotFound):
		return &briefs.NotFoundError{Code: "404", Message: "this project has no Google Ads connection; connect it before reading search terms"}
	case errors.Is(rerr, domain.ErrCredentialDecryptionFailed):
		// No error text: the chain ends in the Encryptor's own error.
		slog.ErrorContext(ctx, "search terms read blocked: stored credentials could not be decrypted",
			"project_id", credentialOwnerProject(rerr, projectID), "requested_by_project_id", projectID,
			"brief_id", briefID, "campaign_id", campaignID, "platform", platform)
		return &briefs.InternalServerError{Code: "500", Message: searchTermsReadFailed}
	case errors.Is(rerr, domain.ErrAccountNotSelected):
		slog.WarnContext(ctx, "search terms read blocked: no ad account selected on the connection",
			append(logFields, "reason", unusableConnectionReason(rerr))...)
		return &briefs.ConflictError{Code: "409", Message: "this project's Google Ads connection has no ad account selected — save one before reading search terms"}
	case errors.Is(rerr, domain.ErrConnectionNotUsable):
		slog.WarnContext(ctx, "search terms read blocked: the connection is not usable",
			append(logFields, "reason", unusableConnectionReason(rerr))...)
		return &briefs.ConflictError{Code: "409", Message: "this project's Google Ads connection is not usable — reconnect it before reading search terms"}
	default:
		slog.WarnContext(ctx, "search terms read failed upstream", append(logFields, "error", safeErrSummary(rerr))...)
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: searchTermsReadFailed}
	}
}
