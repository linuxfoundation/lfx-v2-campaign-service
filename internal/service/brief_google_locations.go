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

// GoogleLocationsReader is an OPTIONAL dispatcher capability (C18 / G30, #1060, Google Ads only):
// read a campaign's location criteria. Type-asserted, so a dispatcher without it yields
// ErrGoogleLocationsUnsupported → 400.
type GoogleLocationsReader interface {
	ReadGoogleLocations(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign) (*model.GoogleLocations, error)
}

// GoogleLocationsWriter is an OPTIONAL dispatcher capability (C18 / G30, #1060, Google Ads only):
// set a live campaign's locations and return them as read back. An unconfirmed write carries
// Unconfirmed() true; a refusal carries LocationsRefusalReason() and wraps
// domain.ErrGoogleLocationsRejected (400) or domain.ErrGoogleLocationsUnwritable (409).
type GoogleLocationsWriter interface {
	WriteGoogleLocations(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, change model.GoogleLocationsChange) (*model.GoogleLocations, error)
}

// Upstream latency labels (recordUpstream).
const (
	opReadGoogleLocations  = "read_google_locations"
	opWriteGoogleLocations = "write_google_locations"
)

// ReadCampaignGoogleLocations reads one campaign's locations through its dispatcher. A pure read,
// with the metrics timeout.
func (o *Orchestrator) ReadCampaignGoogleLocations(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign) (*model.GoogleLocations, error) {
	if campaign == nil || strings.TrimSpace(campaign.PlatformCampaignID) == "" {
		return nil, ErrCampaignNotProvisioned
	}
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", domain.ErrGoogleLocationsUnsupported, platform)
	}
	reader, ok := d.(GoogleLocationsReader)
	if !ok {
		return nil, fmt.Errorf("%w: %s", domain.ErrGoogleLocationsUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, metricsCallTimeout)
	defer cancel()
	start := time.Now()
	st, rerr := reader.ReadGoogleLocations(callCtx, projectID, platform, campaign)
	o.recordUpstream(ctx, platform, opReadGoogleLocations, start, rerr)
	if rerr != nil {
		return nil, rerr
	}
	if st == nil {
		return nil, fmt.Errorf("%s locations reader returned a nil result with no error", platform)
	}
	return st, nil
}

// WriteCampaignGoogleLocations routes a location change to its dispatcher, with the toggle
// timeout (a mutation on a live campaign).
func (o *Orchestrator) WriteCampaignGoogleLocations(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, change model.GoogleLocationsChange) (*model.GoogleLocations, error) {
	if campaign == nil || strings.TrimSpace(campaign.PlatformCampaignID) == "" {
		return nil, ErrCampaignNotProvisioned
	}
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", domain.ErrGoogleLocationsUnsupported, platform)
	}
	writer, ok := d.(GoogleLocationsWriter)
	if !ok {
		return nil, fmt.Errorf("%w: %s", domain.ErrGoogleLocationsUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, toggleCallTimeout)
	defer cancel()
	start := time.Now()
	st, werr := writer.WriteGoogleLocations(callCtx, projectID, platform, campaign, change)
	o.recordUpstream(ctx, platform, opWriteGoogleLocations, start, werr)
	if werr != nil {
		return nil, werr
	}
	if st == nil {
		return nil, fmt.Errorf("%s locations writer returned a nil result with no error", platform)
	}
	return st, nil
}

// googleLocationsReadFailed is the client message for every failure an operator cannot act on
// beyond a retry; the specifics go to the log only.
const googleLocationsReadFailed = "the campaign's locations could not be read"

// googleLocationsWriteFailed is the write's counterpart.
const googleLocationsWriteFailed = "the campaign's locations could not be changed; the campaign was not modified"

// GetGoogleLocations reads a Google Ads campaign's locations (C18, #1060). A pure read: nothing
// is written to the platform or persisted.
func (s *BriefService) GetGoogleLocations(ctx context.Context, p *briefs.GetGoogleLocationsPayload) (*briefs.GoogleLocations, error) {
	_, campaignRepo, _, orch, err := s.ready()
	if err != nil {
		return nil, err
	}
	existing, gerr := campaignRepo.GetCampaign(ctx, p.ProjectID, p.BriefID, p.CampaignID)
	if gerr != nil {
		return nil, mapBriefErr(gerr)
	}
	if existing.Platform != model.ProviderGoogleAds {
		return nil, &briefs.BadRequestError{Code: "400", Message: "locations apply to Google Ads campaigns only"}
	}
	st, rerr := orch.ReadCampaignGoogleLocations(ctx, p.ProjectID, existing.Platform, existing)
	if rerr != nil {
		return nil, classifyGoogleLocationsError(ctx, "read", p.ProjectID, p.BriefID, p.CampaignID, existing.Platform, rerr)
	}
	return googleLocationsToAPI(existing, st), nil
}

// UpdateGoogleLocations sets a live Google Ads campaign's locations (C18, #1060). Nothing is
// persisted on the row, so there is no If-Match, ETag or index event; Google's
// campaignCriteria:mutate is the record. The campaign's write claim is held across the criteria
// read, the mutate and the re-read, so two changes cannot both plan against the same read and
// together remove every location; a second change while one runs is a retryable 409. Role
// gating is the gateway's (campaign_manager, under /briefs/**).
func (s *BriefService) UpdateGoogleLocations(ctx context.Context, p *briefs.UpdateGoogleLocationsPayload) (*briefs.GoogleLocations, error) {
	_, campaignRepo, _, orch, err := s.ready()
	if err != nil {
		return nil, err
	}
	// An absent excluded_geo_targets keeps the current exclusions; an empty one, or
	// clear_excluded_geo_targets, clears them. The flag exists because a generated client drops an
	// empty list (omitempty), so [] reaches the wire only from a raw HTTP caller.
	if p.ClearExcludedGeoTargets && len(p.ExcludedGeoTargets) > 0 {
		return nil, &briefs.BadRequestError{Code: "400", Message: "send either excluded_geo_targets or clear_excluded_geo_targets, not both"}
	}
	change := model.GoogleLocationsChange{Targeted: p.GeoTargets, Excluded: p.ExcludedGeoTargets,
		KeepExcluded: p.ExcludedGeoTargets == nil && !p.ClearExcludedGeoTargets}
	existing, gerr := campaignRepo.GetCampaign(ctx, p.ProjectID, p.BriefID, p.CampaignID)
	if gerr != nil {
		return nil, mapBriefErr(gerr)
	}
	if existing.Platform != model.ProviderGoogleAds {
		return nil, &briefs.BadRequestError{Code: "400", Message: "locations apply to Google Ads campaigns only"}
	}
	_, lockToken, cerr := campaignRepo.ClaimCampaignVersion(ctx, p.ProjectID, p.BriefID, p.CampaignID, existing.Version)
	if cerr != nil {
		if errors.Is(cerr, domain.ErrPreconditionFailed) {
			// The caller sent no ETag: the row moved between the read and the claim.
			return nil, &briefs.ConflictError{Code: "409", Message: "the campaign changed while this request was being prepared; retry the location change"}
		}
		return nil, mapBriefErr(cerr)
	}
	defer func() { _ = campaignRepo.ReleaseCampaignLock(context.WithoutCancel(ctx), lockToken) }()
	st, werr := orch.WriteCampaignGoogleLocations(ctx, p.ProjectID, existing.Platform, existing, change)
	if werr != nil {
		return nil, classifyGoogleLocationsError(ctx, "write", p.ProjectID, p.BriefID, p.CampaignID, existing.Platform, werr)
	}
	msg := "google ads campaign locations changed"
	if st.Added+st.Removed == 0 {
		msg = "google ads campaign locations already as asked; nothing sent"
	}
	slog.InfoContext(ctx, msg,
		"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", p.CampaignID,
		"platform_campaign_id", existing.PlatformCampaignID, "targeted", len(st.Targeted),
		"excluded", len(st.Excluded), "added", st.Added, "removed", st.Removed)
	return googleLocationsToAPI(existing, st), nil
}

// googleLocationsToAPI converts the model to the wire shape. The lists are never null.
func googleLocationsToAPI(c *model.Campaign, st *model.GoogleLocations) *briefs.GoogleLocations {
	return &briefs.GoogleLocations{
		CampaignID:         c.ID,
		PlatformCampaignID: c.PlatformCampaignID,
		ChannelType:        st.ChannelType,
		GeoTargets:         append([]string{}, st.Targeted...),
		ExcludedGeoTargets: append([]string{}, st.Excluded...),
		ProximityTargets:   st.ProximityTargets,
		Editable:           st.Editable,
		Added:              st.Added,
		Removed:            st.Removed,
	}
}

// classifyGoogleLocationsError maps a read or write failure to the declared statuses, as
// classifyBidStrategyError does.
func classifyGoogleLocationsError(ctx context.Context, verb, projectID, briefID, campaignID string, platform model.Provider, err error) error {
	logFields := []any{"project_id", projectID, "brief_id", briefID, "campaign_id", campaignID, "platform", platform, "op", verb}
	failed := googleLocationsReadFailed
	if verb == "write" {
		failed = googleLocationsWriteFailed
	}
	var refused interface{ LocationsRefusalReason() string }
	var unconfirmed interface{ Unconfirmed() bool }
	reason := func() string {
		if errors.As(err, &refused) {
			return ": " + safeErrSummary(errors.New(refused.LocationsRefusalReason()))
		}
		return ""
	}
	switch {
	case errors.Is(err, domain.ErrGoogleLocationsUnsupported):
		return &briefs.BadRequestError{Code: "400", Message: "location changes are supported for Google Ads campaigns only"}
	case errors.Is(err, ErrCampaignNotProvisioned):
		return &briefs.ConflictError{Code: "409", Message: "campaign is not fully provisioned — it has no platform campaign id yet"}
	case errors.Is(err, domain.ErrGoogleLocationsRejected):
		slog.InfoContext(ctx, "google ads locations change refused", append(logFields, "error", safeErrSummary(err))...)
		return &briefs.BadRequestError{Code: "400", Message: "the requested locations are not accepted" + reason()}
	case errors.Is(err, domain.ErrGoogleLocationsUnwritable):
		slog.WarnContext(ctx, "google ads locations cannot be changed here", append(logFields, "error", safeErrSummary(err))...)
		return &briefs.ConflictError{Code: "409", Message: "this campaign's locations cannot be changed here" + reason()}
	case errors.Is(err, domain.ErrPlatformCampaignAbsent):
		slog.WarnContext(ctx, "google ads locations: google holds no campaign with this id", logFields...)
		return &briefs.NotFoundError{Code: "404", Message: "Google holds no campaign with this id — it may have been deleted upstream"}
	case errors.Is(err, domain.ErrCampaignProvenanceUnknown):
		slog.WarnContext(ctx, "google ads locations blocked: campaign does not record which customer it was created under",
			append(logFields, "error", safeErrSummary(err))...)
		return &briefs.ConflictError{Code: "409", Message: "this campaign does not record which ad account it was created under, so its locations cannot be used safely — it must be re-dispatched first"}
	case errors.Is(err, ErrCampaignAccountMismatch), errors.Is(err, domain.ErrCampaignAccountMismatch):
		slog.WarnContext(ctx, "google ads locations blocked: campaign belongs to a different customer than the current connection",
			append(logFields, "error", safeErrSummary(err))...)
		return &briefs.ConflictError{Code: "409", Message: "the campaign belongs to a different ad account than this project's current connection — reconnect the original account"}
	case errors.Is(err, domain.ErrSystemConnectionNotUsable):
		slog.ErrorContext(ctx, "the LF system connection is not usable; google ads locations calls are failing for every project without its own connection",
			append(logFields, "reason", unusableConnectionReason(err))...)
		return &briefs.InternalServerError{Code: "500", Message: failed}
	case errors.Is(err, domain.ErrSystemConnectionMissing):
		slog.ErrorContext(ctx, "the LF system connection is not installed; google ads locations calls are failing while force-system mode is on", logFields...)
		return &briefs.InternalServerError{Code: "500", Message: failed}
	case errors.Is(err, domain.ErrNotFound):
		return &briefs.NotFoundError{Code: "404", Message: "this project has no Google Ads connection; connect it first"}
	case errors.Is(err, domain.ErrCredentialDecryptionFailed):
		slog.ErrorContext(ctx, "google ads locations blocked: stored credentials could not be decrypted",
			"project_id", credentialOwnerProject(err, projectID), "requested_by_project_id", projectID,
			"brief_id", briefID, "campaign_id", campaignID, "platform", platform)
		return &briefs.InternalServerError{Code: "500", Message: failed}
	case errors.Is(err, domain.ErrAccountNotSelected):
		slog.WarnContext(ctx, "google ads locations blocked: no ad account selected on the connection",
			append(logFields, "reason", unusableConnectionReason(err))...)
		return &briefs.ConflictError{Code: "409", Message: "this project's Google Ads connection has no ad account selected — save one first"}
	case errors.Is(err, domain.ErrConnectionNotUsable):
		slog.WarnContext(ctx, "google ads locations blocked: the connection is not usable",
			append(logFields, "reason", unusableConnectionReason(err))...)
		return &briefs.ConflictError{Code: "409", Message: "this project's Google Ads connection is not usable — reconnect it first"}
	case verb == "write" && errors.As(err, &unconfirmed) && unconfirmed.Unconfirmed():
		slog.WarnContext(ctx, "google ads locations change is UNCONFIRMED (Google may or may not reflect it)",
			append(logFields, "error", safeErrSummary(err))...)
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: "the location change is unconfirmed — it may or may not have been applied on Google Ads; read the locations again before retrying"}
	default:
		slog.WarnContext(ctx, "google ads locations call failed upstream", append(logFields, "error", safeErrSummary(err))...)
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: failed}
	}
}
