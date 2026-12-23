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
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/googleads"
)

// GoogleSearchThemesReader is an OPTIONAL dispatcher capability (C20 / G33, #1076, Google Ads
// only): read a Performance Max campaign's asset groups and their search themes. Type-asserted,
// so a dispatcher without it yields ErrGoogleSearchThemesUnsupported → 400.
type GoogleSearchThemesReader interface {
	ReadGoogleSearchThemes(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign) (*model.GoogleSearchThemes, error)
}

// GoogleSearchThemesWriter is an OPTIONAL dispatcher capability (C20 / G33, #1076, Google Ads
// only): set one asset group's search themes and return the group as read back. An unconfirmed
// write carries Unconfirmed() true; a refusal carries SearchThemesRefusalReason() and wraps
// domain.ErrGoogleSearchThemesRejected (400), domain.ErrGoogleSearchThemesUnwritable (409) or
// domain.ErrGoogleAssetGroupAbsent (404).
type GoogleSearchThemesWriter interface {
	WriteGoogleSearchThemes(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, change model.GoogleSearchThemesChange) (*model.GoogleSearchThemesResult, error)
}

// Upstream latency labels (recordUpstream).
const (
	opReadGoogleSearchThemes  = "read_google_search_themes"
	opWriteGoogleSearchThemes = "write_google_search_themes"
)

// ReadCampaignGoogleSearchThemes reads one campaign's search themes through its dispatcher. A
// pure read, with the metrics timeout.
func (o *Orchestrator) ReadCampaignGoogleSearchThemes(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign) (*model.GoogleSearchThemes, error) {
	if campaign == nil || strings.TrimSpace(campaign.PlatformCampaignID) == "" {
		return nil, ErrCampaignNotProvisioned
	}
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", domain.ErrGoogleSearchThemesUnsupported, platform)
	}
	reader, ok := d.(GoogleSearchThemesReader)
	if !ok {
		return nil, fmt.Errorf("%w: %s", domain.ErrGoogleSearchThemesUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, metricsCallTimeout)
	defer cancel()
	start := time.Now()
	st, rerr := reader.ReadGoogleSearchThemes(callCtx, projectID, platform, campaign)
	o.recordUpstream(ctx, platform, opReadGoogleSearchThemes, start, rerr)
	if rerr != nil {
		return nil, rerr
	}
	if st == nil {
		return nil, fmt.Errorf("%s search themes reader returned a nil result with no error", platform)
	}
	return st, nil
}

// WriteCampaignGoogleSearchThemes routes a search theme change to its dispatcher, with the
// toggle timeout (a mutation on a live campaign).
func (o *Orchestrator) WriteCampaignGoogleSearchThemes(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, change model.GoogleSearchThemesChange) (*model.GoogleSearchThemesResult, error) {
	if campaign == nil || strings.TrimSpace(campaign.PlatformCampaignID) == "" {
		return nil, ErrCampaignNotProvisioned
	}
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", domain.ErrGoogleSearchThemesUnsupported, platform)
	}
	writer, ok := d.(GoogleSearchThemesWriter)
	if !ok {
		return nil, fmt.Errorf("%w: %s", domain.ErrGoogleSearchThemesUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, toggleCallTimeout)
	defer cancel()
	start := time.Now()
	st, werr := writer.WriteGoogleSearchThemes(callCtx, projectID, platform, campaign, change)
	o.recordUpstream(ctx, platform, opWriteGoogleSearchThemes, start, werr)
	if werr != nil {
		return nil, werr
	}
	if st == nil {
		return nil, fmt.Errorf("%s search themes writer returned a nil result with no error", platform)
	}
	return st, nil
}

// googleSearchThemesReadFailed is the client message for every failure an operator cannot act on
// beyond a retry; the specifics go to the log only.
const googleSearchThemesReadFailed = "the campaign's search themes could not be read"

// googleSearchThemesWriteFailed is the write's counterpart.
const googleSearchThemesWriteFailed = "the asset group's search themes could not be changed; the campaign was not modified"

// GetGoogleSearchThemes reads a Google Ads Performance Max campaign's asset groups and search
// themes (C20, #1076). A pure read: nothing is written to the platform or persisted.
func (s *BriefService) GetGoogleSearchThemes(ctx context.Context, p *briefs.GetGoogleSearchThemesPayload) (*briefs.GoogleSearchThemes, error) {
	_, campaignRepo, _, orch, err := s.ready()
	if err != nil {
		return nil, err
	}
	existing, gerr := campaignRepo.GetCampaign(ctx, p.ProjectID, p.BriefID, p.CampaignID)
	if gerr != nil {
		return nil, mapBriefErr(gerr)
	}
	if existing.Platform != model.ProviderGoogleAds {
		return nil, &briefs.BadRequestError{Code: "400", Message: "search themes apply to Google Ads campaigns only"}
	}
	st, rerr := orch.ReadCampaignGoogleSearchThemes(ctx, p.ProjectID, existing.Platform, existing)
	if rerr != nil {
		return nil, classifyGoogleSearchThemesError(ctx, "read", p.ProjectID, p.BriefID, p.CampaignID, existing.Platform, rerr)
	}
	out := &briefs.GoogleSearchThemes{
		CampaignID:         existing.ID,
		PlatformCampaignID: existing.PlatformCampaignID,
		ChannelType:        st.ChannelType,
		Editable:           st.Editable,
		MaxSearchThemes:    googleads.MaxSearchThemes,
		AssetGroups:        make([]*briefs.GoogleSearchThemeAssetGroup, 0, len(st.AssetGroups)),
	}
	for i := range st.AssetGroups {
		out.AssetGroups = append(out.AssetGroups, googleSearchThemeGroupToAPI(&st.AssetGroups[i]))
	}
	return out, nil
}

// UpdateGoogleSearchThemes sets one asset group's search themes on a live Google Ads Performance
// Max campaign (C20, #1076). Nothing is persisted on the row, so there is no If-Match, ETag or
// index event; Google's assetGroupSignals:mutate is the record. The campaign's write claim is held
// across the read, the mutate and the re-read, as the location change holds it, so two changes
// cannot both plan against the same read; a second change while one runs is a retryable 409. Role
// gating is the gateway's (campaign_manager, under /briefs/**).
func (s *BriefService) UpdateGoogleSearchThemes(ctx context.Context, p *briefs.UpdateGoogleSearchThemesPayload) (*briefs.GoogleSearchThemesChange, error) {
	_, campaignRepo, _, orch, err := s.ready()
	if err != nil {
		return nil, err
	}
	// An empty search_themes, or clear_search_themes, removes every theme. The flag exists because
	// a generated client drops an empty list (omitempty), so [] reaches the wire only from a raw
	// HTTP caller; an absent list without the flag is refused rather than read as "clear".
	switch {
	case p.ClearSearchThemes && len(p.SearchThemes) > 0:
		return nil, &briefs.BadRequestError{Code: "400", Message: "send either search_themes or clear_search_themes, not both"}
	case p.SearchThemes == nil && !p.ClearSearchThemes:
		return nil, &briefs.BadRequestError{Code: "400", Message: "send search_themes (the full list for the asset group), or clear_search_themes true to remove every theme"}
	}
	change := model.GoogleSearchThemesChange{AssetGroupID: p.AssetGroupID, Themes: append([]string{}, p.SearchThemes...)}
	existing, gerr := campaignRepo.GetCampaign(ctx, p.ProjectID, p.BriefID, p.CampaignID)
	if gerr != nil {
		return nil, mapBriefErr(gerr)
	}
	if existing.Platform != model.ProviderGoogleAds {
		return nil, &briefs.BadRequestError{Code: "400", Message: "search themes apply to Google Ads campaigns only"}
	}
	_, lockToken, cerr := campaignRepo.ClaimCampaignVersion(ctx, p.ProjectID, p.BriefID, p.CampaignID, existing.Version)
	if cerr != nil {
		if errors.Is(cerr, domain.ErrPreconditionFailed) {
			// The caller sent no ETag: the row moved between the read and the claim.
			return nil, &briefs.ConflictError{Code: "409", Message: "the campaign changed while this request was being prepared; retry the search theme change"}
		}
		return nil, mapBriefErr(cerr)
	}
	releaseNow := true
	defer func() {
		if releaseNow {
			_ = campaignRepo.ReleaseCampaignLock(context.WithoutCancel(ctx), lockToken)
		}
	}()
	st, werr := orch.WriteCampaignGoogleSearchThemes(ctx, p.ProjectID, existing.Platform, existing, change)
	if werr != nil {
		// UNCONFIRMED: the mutate may still land. The claim is held for the cooldown, as the asset
		// change holds it, so a following change cannot plan against a read taken before it lands
		// (removing the wrong signals, or checking the 50-theme cap against a stale set).
		var unconfirmed interface{ Unconfirmed() bool }
		if errors.As(werr, &unconfirmed) && unconfirmed.Unconfirmed() {
			releaseNow = false
			campaignRepo.ReleaseCampaignLockAfterCooldown(lockToken, unconfirmedLockCooldown)
		}
		return nil, classifyGoogleSearchThemesError(ctx, "write", p.ProjectID, p.BriefID, p.CampaignID, existing.Platform, werr)
	}
	msg := "google ads search themes changed"
	if st.Added+st.Removed == 0 {
		msg = "google ads search themes already as asked; nothing sent"
	}
	slog.InfoContext(ctx, msg,
		"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", p.CampaignID,
		"platform_campaign_id", existing.PlatformCampaignID, "asset_group_id", st.AssetGroup.ID,
		"search_themes", len(st.AssetGroup.Themes), "added", st.Added, "removed", st.Removed)
	return &briefs.GoogleSearchThemesChange{
		CampaignID:         existing.ID,
		PlatformCampaignID: existing.PlatformCampaignID,
		AssetGroup:         googleSearchThemeGroupToAPI(&st.AssetGroup),
		Added:              st.Added,
		Removed:            st.Removed,
	}, nil
}

// googleSearchThemeGroupToAPI converts one asset group to the wire shape. The list is never null.
func googleSearchThemeGroupToAPI(g *model.GoogleSearchThemeAssetGroup) *briefs.GoogleSearchThemeAssetGroup {
	return &briefs.GoogleSearchThemeAssetGroup{
		AssetGroupID:    g.ID,
		AssetGroupName:  g.Name,
		Status:          g.Status,
		SearchThemes:    append([]string{}, g.Themes...),
		AudienceSignals: g.AudienceSignals,
	}
}

// classifyGoogleSearchThemesError maps a read or write failure to the declared statuses, as
// classifyBidStrategyError does.
func classifyGoogleSearchThemesError(ctx context.Context, verb, projectID, briefID, campaignID string, platform model.Provider, err error) error {
	logFields := []any{"project_id", projectID, "brief_id", briefID, "campaign_id", campaignID, "platform", platform, "op", verb}
	failed := googleSearchThemesReadFailed
	if verb == "write" {
		failed = googleSearchThemesWriteFailed
	}
	var refused interface{ SearchThemesRefusalReason() string }
	var unconfirmed interface{ Unconfirmed() bool }
	reason := func() string {
		if errors.As(err, &refused) {
			return ": " + safeErrSummary(errors.New(refused.SearchThemesRefusalReason()))
		}
		return ""
	}
	switch {
	case errors.Is(err, domain.ErrGoogleSearchThemesUnsupported):
		return &briefs.BadRequestError{Code: "400", Message: "search themes are supported for Google Ads campaigns only"}
	case errors.Is(err, ErrCampaignNotProvisioned):
		return &briefs.ConflictError{Code: "409", Message: "campaign is not fully provisioned — it has no platform campaign id yet"}
	case errors.Is(err, domain.ErrGoogleSearchThemesRejected):
		slog.InfoContext(ctx, "google ads search theme change refused", append(logFields, "error", safeErrSummary(err))...)
		return &briefs.BadRequestError{Code: "400", Message: "the requested search themes are not accepted" + reason()}
	case errors.Is(err, domain.ErrGoogleSearchThemesUnwritable):
		slog.WarnContext(ctx, "google ads search themes cannot be changed here", append(logFields, "error", safeErrSummary(err))...)
		if verb == "read" {
			return &briefs.ConflictError{Code: "409", Message: "this campaign's search themes cannot be read here" + reason()}
		}
		return &briefs.ConflictError{Code: "409", Message: "this campaign's search themes cannot be changed here" + reason()}
	case errors.Is(err, domain.ErrGoogleAssetGroupAbsent):
		slog.WarnContext(ctx, "google ads search themes: google holds no live asset group with this id in the campaign", logFields...)
		return &briefs.NotFoundError{Code: "404", Message: "Google holds no live asset group with this id in the campaign"}
	case errors.Is(err, domain.ErrPlatformCampaignAbsent):
		slog.WarnContext(ctx, "google ads search themes: google holds no campaign with this id", logFields...)
		return &briefs.NotFoundError{Code: "404", Message: "Google holds no campaign with this id — it may have been deleted upstream"}
	case errors.Is(err, domain.ErrCampaignProvenanceUnknown):
		slog.WarnContext(ctx, "google ads search themes blocked: campaign does not record which customer it was created under",
			append(logFields, "error", safeErrSummary(err))...)
		return &briefs.ConflictError{Code: "409", Message: "this campaign does not record which ad account it was created under, so its search themes cannot be used safely — it must be re-dispatched first"}
	case errors.Is(err, ErrCampaignAccountMismatch), errors.Is(err, domain.ErrCampaignAccountMismatch):
		slog.WarnContext(ctx, "google ads search themes blocked: campaign belongs to a different customer than the current connection",
			append(logFields, "error", safeErrSummary(err))...)
		return &briefs.ConflictError{Code: "409", Message: "the campaign belongs to a different ad account than this project's current connection — reconnect the original account"}
	case errors.Is(err, domain.ErrSystemConnectionNotUsable):
		slog.ErrorContext(ctx, "the LF system connection is not usable; google ads search themes calls are failing for every project without its own connection",
			append(logFields, "reason", unusableConnectionReason(err))...)
		return &briefs.InternalServerError{Code: "500", Message: failed}
	case errors.Is(err, domain.ErrSystemConnectionMissing):
		slog.ErrorContext(ctx, "the LF system connection is not installed; google ads search themes calls are failing while force-system mode is on", logFields...)
		return &briefs.InternalServerError{Code: "500", Message: failed}
	case errors.Is(err, domain.ErrNotFound):
		return &briefs.NotFoundError{Code: "404", Message: "this project has no Google Ads connection; connect it first"}
	case errors.Is(err, domain.ErrCredentialDecryptionFailed):
		slog.ErrorContext(ctx, "google ads search themes blocked: stored credentials could not be decrypted",
			"project_id", credentialOwnerProject(err, projectID), "requested_by_project_id", projectID,
			"brief_id", briefID, "campaign_id", campaignID, "platform", platform)
		return &briefs.InternalServerError{Code: "500", Message: failed}
	case errors.Is(err, domain.ErrAccountNotSelected):
		slog.WarnContext(ctx, "google ads search themes blocked: no ad account selected on the connection",
			append(logFields, "reason", unusableConnectionReason(err))...)
		return &briefs.ConflictError{Code: "409", Message: "this project's Google Ads connection has no ad account selected — save one first"}
	case errors.Is(err, domain.ErrConnectionNotUsable):
		slog.WarnContext(ctx, "google ads search themes blocked: the connection is not usable",
			append(logFields, "reason", unusableConnectionReason(err))...)
		return &briefs.ConflictError{Code: "409", Message: "this project's Google Ads connection is not usable — reconnect it first"}
	case verb == "write" && errors.As(err, &unconfirmed) && unconfirmed.Unconfirmed():
		slog.WarnContext(ctx, "google ads search themes change is UNCONFIRMED (Google may or may not reflect it)",
			append(logFields, "error", safeErrSummary(err))...)
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: "the search theme change is unconfirmed — it may or may not have been applied on Google Ads; read the search themes again before retrying"}
	default:
		slog.WarnContext(ctx, "google ads search themes call failed upstream", append(logFields, "error", safeErrSummary(err))...)
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: failed}
	}
}
