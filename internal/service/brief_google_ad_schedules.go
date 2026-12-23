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

// GoogleAdSchedulesReader is an OPTIONAL dispatcher capability (C18 / G30, #1079, Google Ads
// only): read a campaign's ad schedule. Type-asserted, so a dispatcher without it yields
// ErrGoogleAdSchedulesUnsupported → 400.
type GoogleAdSchedulesReader interface {
	ReadGoogleAdSchedules(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign) (*model.GoogleAdSchedules, error)
}

// GoogleAdSchedulesWriter is an OPTIONAL dispatcher capability (C18 / G30, #1079, Google Ads
// only): set a live campaign's ad schedule and return it as read back. An unconfirmed write
// carries Unconfirmed() true; a refusal carries AdSchedulesRefusalReason() and wraps
// domain.ErrGoogleAdSchedulesRejected (400) or domain.ErrGoogleAdSchedulesUnwritable (409).
type GoogleAdSchedulesWriter interface {
	WriteGoogleAdSchedules(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, change model.GoogleAdSchedulesChange) (*model.GoogleAdSchedules, error)
}

// Upstream latency labels (recordUpstream).
const (
	opReadGoogleAdSchedules  = "read_google_ad_schedules"
	opWriteGoogleAdSchedules = "write_google_ad_schedules"
)

// ReadCampaignGoogleAdSchedules reads one campaign's ad schedule through its dispatcher. A pure
// read, with the metrics timeout.
func (o *Orchestrator) ReadCampaignGoogleAdSchedules(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign) (*model.GoogleAdSchedules, error) {
	if campaign == nil || strings.TrimSpace(campaign.PlatformCampaignID) == "" {
		return nil, ErrCampaignNotProvisioned
	}
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", domain.ErrGoogleAdSchedulesUnsupported, platform)
	}
	reader, ok := d.(GoogleAdSchedulesReader)
	if !ok {
		return nil, fmt.Errorf("%w: %s", domain.ErrGoogleAdSchedulesUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, metricsCallTimeout)
	defer cancel()
	start := time.Now()
	st, rerr := reader.ReadGoogleAdSchedules(callCtx, projectID, platform, campaign)
	o.recordUpstream(ctx, platform, opReadGoogleAdSchedules, start, rerr)
	if rerr != nil {
		return nil, rerr
	}
	if st == nil {
		return nil, fmt.Errorf("%s ad schedule reader returned a nil result with no error", platform)
	}
	return st, nil
}

// WriteCampaignGoogleAdSchedules routes an ad schedule change to its dispatcher, with the toggle
// timeout (a mutation on a live campaign).
func (o *Orchestrator) WriteCampaignGoogleAdSchedules(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, change model.GoogleAdSchedulesChange) (*model.GoogleAdSchedules, error) {
	if campaign == nil || strings.TrimSpace(campaign.PlatformCampaignID) == "" {
		return nil, ErrCampaignNotProvisioned
	}
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", domain.ErrGoogleAdSchedulesUnsupported, platform)
	}
	writer, ok := d.(GoogleAdSchedulesWriter)
	if !ok {
		return nil, fmt.Errorf("%w: %s", domain.ErrGoogleAdSchedulesUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, toggleCallTimeout)
	defer cancel()
	start := time.Now()
	st, werr := writer.WriteGoogleAdSchedules(callCtx, projectID, platform, campaign, change)
	o.recordUpstream(ctx, platform, opWriteGoogleAdSchedules, start, werr)
	if werr != nil {
		return nil, werr
	}
	if st == nil {
		return nil, fmt.Errorf("%s ad schedule writer returned a nil result with no error", platform)
	}
	return st, nil
}

// googleAdSchedulesReadFailed is the client message for every failure an operator cannot act on
// beyond a retry; the specifics go to the log only.
const googleAdSchedulesReadFailed = "the campaign's ad schedule could not be read"

// googleAdSchedulesWriteFailed is the write's counterpart.
const googleAdSchedulesWriteFailed = "the campaign's ad schedule could not be changed; the campaign was not modified"

// GetGoogleAdSchedules reads a Google Ads campaign's ad schedule (C18, #1079). A pure read:
// nothing is written to the platform or persisted.
func (s *BriefService) GetGoogleAdSchedules(ctx context.Context, p *briefs.GetGoogleAdSchedulesPayload) (*briefs.GoogleAdSchedules, error) {
	_, campaignRepo, _, orch, err := s.ready()
	if err != nil {
		return nil, err
	}
	existing, gerr := campaignRepo.GetCampaign(ctx, p.ProjectID, p.BriefID, p.CampaignID)
	if gerr != nil {
		return nil, mapBriefErr(gerr)
	}
	if existing.Platform != model.ProviderGoogleAds {
		return nil, &briefs.BadRequestError{Code: "400", Message: "ad schedules apply to Google Ads campaigns only"}
	}
	st, rerr := orch.ReadCampaignGoogleAdSchedules(ctx, p.ProjectID, existing.Platform, existing)
	if rerr != nil {
		return nil, classifyGoogleAdSchedulesError(ctx, "read", p.ProjectID, p.BriefID, p.CampaignID, existing.Platform, rerr)
	}
	return googleAdSchedulesToAPI(existing, st), nil
}

// UpdateGoogleAdSchedules sets a live Google Ads campaign's ad schedule (C18, #1079). Nothing is
// persisted on the row, so there is no If-Match, ETag or index event; Google's
// campaignCriteria:mutate is the record. The campaign's write claim is held across the criteria
// read, the mutate and the re-read, as the location change holds it, and after an unconfirmed
// write for unconfirmedLockCooldown, so two changes cannot both plan against the same read; a
// second change while one runs is a retryable 409. Role gating is
// the gateway's (campaign_manager, under /briefs/**).
func (s *BriefService) UpdateGoogleAdSchedules(ctx context.Context, p *briefs.UpdateGoogleAdSchedulesPayload) (*briefs.GoogleAdSchedules, error) {
	_, campaignRepo, _, orch, err := s.ready()
	if err != nil {
		return nil, err
	}
	// An empty ad_schedules, or clear_ad_schedules, removes every interval. The flag exists because
	// a generated client drops an empty list (omitempty), so [] reaches the wire only from a raw
	// HTTP caller; an absent list without the flag is refused rather than read as "clear".
	switch {
	case p.ClearAdSchedules && len(p.AdSchedules) > 0:
		return nil, &briefs.BadRequestError{Code: "400", Message: "send either ad_schedules or clear_ad_schedules, not both"}
	case p.AdSchedules == nil && !p.ClearAdSchedules:
		return nil, &briefs.BadRequestError{Code: "400", Message: "send ad_schedules (the full list of intervals), or clear_ad_schedules true to serve around the clock"}
	}
	change := model.GoogleAdSchedulesChange{Schedules: make([]model.GoogleAdSchedule, 0, len(p.AdSchedules))}
	for _, a := range p.AdSchedules {
		if a == nil {
			return nil, &briefs.BadRequestError{Code: "400", Message: "ad_schedules must not contain null"}
		}
		change.Schedules = append(change.Schedules, model.GoogleAdSchedule{DayOfWeek: a.DayOfWeek, StartHour: a.StartHour, StartMinute: a.StartMinute,
			EndHour: a.EndHour, EndMinute: a.EndMinute, BidModifier: a.BidModifier})
	}
	existing, gerr := campaignRepo.GetCampaign(ctx, p.ProjectID, p.BriefID, p.CampaignID)
	if gerr != nil {
		return nil, mapBriefErr(gerr)
	}
	if existing.Platform != model.ProviderGoogleAds {
		return nil, &briefs.BadRequestError{Code: "400", Message: "ad schedules apply to Google Ads campaigns only"}
	}
	_, lockToken, cerr := campaignRepo.ClaimCampaignVersion(ctx, p.ProjectID, p.BriefID, p.CampaignID, existing.Version)
	if cerr != nil {
		if errors.Is(cerr, domain.ErrPreconditionFailed) {
			// The caller sent no ETag: the row moved between the read and the claim.
			return nil, &briefs.ConflictError{Code: "409", Message: "the campaign changed while this request was being prepared; retry the ad schedule change"}
		}
		return nil, mapBriefErr(cerr)
	}
	releaseNow := true
	defer func() {
		if releaseNow {
			_ = campaignRepo.ReleaseCampaignLock(context.WithoutCancel(ctx), lockToken)
		}
	}()
	st, werr := orch.WriteCampaignGoogleAdSchedules(ctx, p.ProjectID, existing.Platform, existing, change)
	if werr != nil {
		// UNCONFIRMED: the mutate may still land. The claim is held for the cooldown, as the asset
		// change holds it, so a following change cannot plan against a read taken before it lands
		// (re-creating an interval that now overlaps, or removing the wrong one).
		var unconfirmed interface{ Unconfirmed() bool }
		if errors.As(werr, &unconfirmed) && unconfirmed.Unconfirmed() {
			releaseNow = false
			campaignRepo.ReleaseCampaignLockAfterCooldown(lockToken, unconfirmedLockCooldown)
		}
		return nil, classifyGoogleAdSchedulesError(ctx, "write", p.ProjectID, p.BriefID, p.CampaignID, existing.Platform, werr)
	}
	msg := "google ads campaign ad schedule changed"
	if st.Added+st.Removed+st.Updated == 0 {
		msg = "google ads campaign ad schedule already as asked; nothing sent"
	}
	slog.InfoContext(ctx, msg,
		"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", p.CampaignID,
		"platform_campaign_id", existing.PlatformCampaignID, "intervals", len(st.Schedules),
		"added", st.Added, "removed", st.Removed, "updated", st.Updated)
	return googleAdSchedulesToAPI(existing, st), nil
}

// googleAdSchedulesToAPI converts the model to the wire shape. The list is never null.
func googleAdSchedulesToAPI(c *model.Campaign, st *model.GoogleAdSchedules) *briefs.GoogleAdSchedules {
	out := &briefs.GoogleAdSchedules{
		CampaignID:         c.ID,
		PlatformCampaignID: c.PlatformCampaignID,
		ChannelType:        st.ChannelType,
		Editable:           st.Editable,
		BidModifierAllowed: st.BidModifierAllowed,
		AdSchedules:        make([]*briefs.GoogleAdScheduleInterval, 0, len(st.Schedules)),
		Added:              st.Added,
		Removed:            st.Removed,
		Updated:            st.Updated,
	}
	for _, s := range st.Schedules {
		out.AdSchedules = append(out.AdSchedules, &briefs.GoogleAdScheduleInterval{DayOfWeek: s.DayOfWeek, StartHour: s.StartHour,
			StartMinute: s.StartMinute, EndHour: s.EndHour, EndMinute: s.EndMinute, BidModifier: s.BidModifier})
	}
	return out
}

// classifyGoogleAdSchedulesError maps a read or write failure to the declared statuses, as
// classifyBidStrategyError does.
func classifyGoogleAdSchedulesError(ctx context.Context, verb, projectID, briefID, campaignID string, platform model.Provider, err error) error {
	logFields := []any{"project_id", projectID, "brief_id", briefID, "campaign_id", campaignID, "platform", platform, "op", verb}
	failed := googleAdSchedulesReadFailed
	if verb == "write" {
		failed = googleAdSchedulesWriteFailed
	}
	var refused interface{ AdSchedulesRefusalReason() string }
	var unconfirmed interface{ Unconfirmed() bool }
	reason := func() string {
		if errors.As(err, &refused) {
			return ": " + safeErrSummary(errors.New(refused.AdSchedulesRefusalReason()))
		}
		return ""
	}
	switch {
	case errors.Is(err, domain.ErrGoogleAdSchedulesUnsupported):
		return &briefs.BadRequestError{Code: "400", Message: "ad schedule changes are supported for Google Ads campaigns only"}
	case errors.Is(err, ErrCampaignNotProvisioned):
		return &briefs.ConflictError{Code: "409", Message: "campaign is not fully provisioned — it has no platform campaign id yet"}
	case errors.Is(err, domain.ErrGoogleAdSchedulesRejected):
		slog.InfoContext(ctx, "google ads ad schedule change refused", append(logFields, "error", safeErrSummary(err))...)
		return &briefs.BadRequestError{Code: "400", Message: "the requested ad schedule is not accepted" + reason()}
	case errors.Is(err, domain.ErrGoogleAdSchedulesUnwritable):
		slog.WarnContext(ctx, "google ads ad schedule cannot be changed here", append(logFields, "error", safeErrSummary(err))...)
		return &briefs.ConflictError{Code: "409", Message: "this campaign's ad schedule cannot be changed here" + reason()}
	case errors.Is(err, domain.ErrPlatformCampaignAbsent):
		slog.WarnContext(ctx, "google ads ad schedule: google holds no campaign with this id", logFields...)
		return &briefs.NotFoundError{Code: "404", Message: "Google holds no campaign with this id — it may have been deleted upstream"}
	case errors.Is(err, domain.ErrCampaignProvenanceUnknown):
		slog.WarnContext(ctx, "google ads ad schedule blocked: campaign does not record which customer it was created under",
			append(logFields, "error", safeErrSummary(err))...)
		return &briefs.ConflictError{Code: "409", Message: "this campaign does not record which ad account it was created under, so its ad schedule cannot be used safely — it must be re-dispatched first"}
	case errors.Is(err, ErrCampaignAccountMismatch), errors.Is(err, domain.ErrCampaignAccountMismatch):
		slog.WarnContext(ctx, "google ads ad schedule blocked: campaign belongs to a different customer than the current connection",
			append(logFields, "error", safeErrSummary(err))...)
		return &briefs.ConflictError{Code: "409", Message: "the campaign belongs to a different ad account than this project's current connection — reconnect the original account"}
	case errors.Is(err, domain.ErrSystemConnectionNotUsable):
		slog.ErrorContext(ctx, "the LF system connection is not usable; google ads ad schedule calls are failing for every project without its own connection",
			append(logFields, "reason", unusableConnectionReason(err))...)
		return &briefs.InternalServerError{Code: "500", Message: failed}
	case errors.Is(err, domain.ErrSystemConnectionMissing):
		slog.ErrorContext(ctx, "the LF system connection is not installed; google ads ad schedule calls are failing while force-system mode is on", logFields...)
		return &briefs.InternalServerError{Code: "500", Message: failed}
	case errors.Is(err, domain.ErrNotFound):
		return &briefs.NotFoundError{Code: "404", Message: "this project has no Google Ads connection; connect it first"}
	case errors.Is(err, domain.ErrCredentialDecryptionFailed):
		slog.ErrorContext(ctx, "google ads ad schedule blocked: stored credentials could not be decrypted",
			"project_id", credentialOwnerProject(err, projectID), "requested_by_project_id", projectID,
			"brief_id", briefID, "campaign_id", campaignID, "platform", platform)
		return &briefs.InternalServerError{Code: "500", Message: failed}
	case errors.Is(err, domain.ErrAccountNotSelected):
		slog.WarnContext(ctx, "google ads ad schedule blocked: no ad account selected on the connection",
			append(logFields, "reason", unusableConnectionReason(err))...)
		return &briefs.ConflictError{Code: "409", Message: "this project's Google Ads connection has no ad account selected — save one first"}
	case errors.Is(err, domain.ErrConnectionNotUsable):
		slog.WarnContext(ctx, "google ads ad schedule blocked: the connection is not usable",
			append(logFields, "reason", unusableConnectionReason(err))...)
		return &briefs.ConflictError{Code: "409", Message: "this project's Google Ads connection is not usable — reconnect it first"}
	case verb == "write" && errors.As(err, &unconfirmed) && unconfirmed.Unconfirmed():
		slog.WarnContext(ctx, "google ads ad schedule change is UNCONFIRMED (Google may or may not reflect it)",
			append(logFields, "error", safeErrSummary(err))...)
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: "the ad schedule change is unconfirmed — it may or may not have been applied on Google Ads; read the ad schedule again before retrying"}
	default:
		slog.WarnContext(ctx, "google ads ad schedule call failed upstream", append(logFields, "error", safeErrSummary(err))...)
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: failed}
	}
}
