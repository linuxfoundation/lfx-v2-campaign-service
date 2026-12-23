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

// GoogleAdTextReader is an OPTIONAL dispatcher capability (C17 step 2, G31, #1101, Google Ads
// only): read one ad's text. Type-asserted, so a dispatcher without it yields
// ErrGoogleAdTextUnsupported → 400.
type GoogleAdTextReader interface {
	ReadGoogleAdText(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, adGroupID, adID string) (*model.GoogleAdText, error)
}

// GoogleAdTextWriter is an OPTIONAL dispatcher capability (C17 step 2, G31, #1101, Google Ads
// only): change one live ad's text and return it as read back. An unconfirmed write carries
// Unconfirmed() true; a refusal carries AdTextRefusalReason() and wraps
// domain.ErrGoogleAdTextRejected (400) or domain.ErrGoogleAdTextUnwritable (409).
type GoogleAdTextWriter interface {
	WriteGoogleAdText(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, change model.GoogleAdTextChange) (*model.GoogleAdText, error)
}

// Upstream latency labels (recordUpstream).
const (
	opReadGoogleAdText  = "read_google_ad_text"
	opWriteGoogleAdText = "write_google_ad_text"
)

// googleAdTextReviewWarning is the sentence a change that sent something carries.
const googleAdTextReviewWarning = "Google reviews the changed text again before it serves; check the ad's approval in Google Ads if it stops serving."

// ReadCampaignGoogleAdText reads one ad's text through its dispatcher. A pure read, with the
// metrics timeout.
func (o *Orchestrator) ReadCampaignGoogleAdText(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, adGroupID, adID string) (*model.GoogleAdText, error) {
	if campaign == nil || strings.TrimSpace(campaign.PlatformCampaignID) == "" {
		return nil, ErrCampaignNotProvisioned
	}
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", domain.ErrGoogleAdTextUnsupported, platform)
	}
	reader, ok := d.(GoogleAdTextReader)
	if !ok {
		return nil, fmt.Errorf("%w: %s", domain.ErrGoogleAdTextUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, metricsCallTimeout)
	defer cancel()
	start := time.Now()
	t, rerr := reader.ReadGoogleAdText(callCtx, projectID, platform, campaign, adGroupID, adID)
	o.recordUpstream(ctx, platform, opReadGoogleAdText, start, rerr)
	if rerr != nil {
		return nil, rerr
	}
	if t == nil {
		return nil, fmt.Errorf("%s ad text reader returned a nil result with no error", platform)
	}
	return t, nil
}

// WriteCampaignGoogleAdText routes an ad text change to its dispatcher, with the toggle timeout
// (a mutation on a live campaign).
func (o *Orchestrator) WriteCampaignGoogleAdText(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, change model.GoogleAdTextChange) (*model.GoogleAdText, error) {
	if campaign == nil || strings.TrimSpace(campaign.PlatformCampaignID) == "" {
		return nil, ErrCampaignNotProvisioned
	}
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", domain.ErrGoogleAdTextUnsupported, platform)
	}
	writer, ok := d.(GoogleAdTextWriter)
	if !ok {
		return nil, fmt.Errorf("%w: %s", domain.ErrGoogleAdTextUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, toggleCallTimeout)
	defer cancel()
	start := time.Now()
	t, werr := writer.WriteGoogleAdText(callCtx, projectID, platform, campaign, change)
	o.recordUpstream(ctx, platform, opWriteGoogleAdText, start, werr)
	if werr != nil {
		return nil, werr
	}
	if t == nil {
		return nil, fmt.Errorf("%s ad text writer returned a nil result with no error", platform)
	}
	return t, nil
}

// googleAdTextReadFailed is the client message for every failure an operator cannot act on
// beyond a retry; the specifics go to the log only.
const googleAdTextReadFailed = "the ad's text could not be read"

// googleAdTextWriteFailed is the write's counterpart.
const googleAdTextWriteFailed = "the ad's text could not be changed; the ad was not modified"

// GetGoogleAdText reads one Google ad's text (C17 step 2, #1101). A pure read: nothing is
// written to the platform or persisted.
func (s *BriefService) GetGoogleAdText(ctx context.Context, p *briefs.GetGoogleAdTextPayload) (*briefs.GoogleAdText, error) {
	_, campaignRepo, _, orch, err := s.ready()
	if err != nil {
		return nil, err
	}
	existing, gerr := campaignRepo.GetCampaign(ctx, p.ProjectID, p.BriefID, p.CampaignID)
	if gerr != nil {
		return nil, mapBriefErr(gerr)
	}
	if existing.Platform != model.ProviderGoogleAds {
		return nil, &briefs.BadRequestError{Code: "400", Message: "ad text applies to Google Ads campaigns only"}
	}
	t, rerr := orch.ReadCampaignGoogleAdText(ctx, p.ProjectID, existing.Platform, existing, p.AdGroupID, p.AdID)
	if rerr != nil {
		return nil, classifyGoogleAdTextError(ctx, "read", p.ProjectID, p.BriefID, p.CampaignID, existing.Platform, rerr)
	}
	return googleAdTextToAPI(existing, t), nil
}

// googleAdTextLinesFromAPI converts a request list; nil stays nil (the field is unchanged).
func googleAdTextLinesFromAPI(field string, in []*briefs.GoogleAdTextLine) ([]model.GoogleAdTextLine, error) {
	if in == nil {
		return nil, nil
	}
	out := make([]model.GoogleAdTextLine, 0, len(in))
	for _, l := range in {
		if l == nil {
			return nil, &briefs.BadRequestError{Code: "400", Message: field + " must not contain null"}
		}
		line := model.GoogleAdTextLine{Text: l.Text}
		if l.PinnedField != nil {
			line.PinnedField = *l.PinnedField
		}
		out = append(out, line)
	}
	return out, nil
}

// UpdateGoogleAdText changes one live Google ad's text (C17 step 2, #1101). Nothing is persisted
// on the row, so there is no If-Match, ETag or index event; Google's ads:mutate is the record. The
// campaign's write claim is held across the ad read, the mutate and the re-read, as the ad
// schedule change holds it, and after an unconfirmed write for unconfirmedLockCooldown, so two
// changes cannot both plan against the same read; a second change while one runs is a retryable
// 409. Role gating is the gateway's (campaign_manager, under /briefs/**).
func (s *BriefService) UpdateGoogleAdText(ctx context.Context, p *briefs.UpdateGoogleAdTextPayload) (*briefs.GoogleAdText, error) {
	_, campaignRepo, _, orch, err := s.ready()
	if err != nil {
		return nil, err
	}
	change := model.GoogleAdTextChange{AdGroupID: p.AdGroupID, AdID: p.AdID, LongHeadline: p.LongHeadline,
		BusinessName: p.BusinessName, Path1: p.Path1, Path2: p.Path2}
	if change.Headlines, err = googleAdTextLinesFromAPI("headlines", p.Headlines); err != nil {
		return nil, err
	}
	if change.Descriptions, err = googleAdTextLinesFromAPI("descriptions", p.Descriptions); err != nil {
		return nil, err
	}
	if change.Headlines == nil && change.Descriptions == nil && change.LongHeadline == nil && change.BusinessName == nil &&
		change.Path1 == nil && change.Path2 == nil {
		return nil, &briefs.BadRequestError{Code: "400", Message: "send at least one of headlines, descriptions, long_headline, business_name, path1, path2"}
	}
	existing, gerr := campaignRepo.GetCampaign(ctx, p.ProjectID, p.BriefID, p.CampaignID)
	if gerr != nil {
		return nil, mapBriefErr(gerr)
	}
	if existing.Platform != model.ProviderGoogleAds {
		return nil, &briefs.BadRequestError{Code: "400", Message: "ad text applies to Google Ads campaigns only"}
	}
	_, lockToken, cerr := campaignRepo.ClaimCampaignVersion(ctx, p.ProjectID, p.BriefID, p.CampaignID, existing.Version)
	if cerr != nil {
		if errors.Is(cerr, domain.ErrPreconditionFailed) {
			// The caller sent no ETag: the row moved between the read and the claim.
			return nil, &briefs.ConflictError{Code: "409", Message: "the campaign changed while this request was being prepared; retry the ad text change"}
		}
		return nil, mapBriefErr(cerr)
	}
	releaseNow := true
	defer func() {
		if releaseNow {
			_ = campaignRepo.ReleaseCampaignLock(context.WithoutCancel(ctx), lockToken)
		}
	}()
	t, werr := orch.WriteCampaignGoogleAdText(ctx, p.ProjectID, existing.Platform, existing, change)
	if werr != nil {
		// UNCONFIRMED: the mutate may still land. The claim is held for the cooldown, as the ad
		// schedule change holds it, so a following change cannot plan against a read taken
		// before it lands.
		var unconfirmed interface{ Unconfirmed() bool }
		if errors.As(werr, &unconfirmed) && unconfirmed.Unconfirmed() {
			releaseNow = false
			campaignRepo.ReleaseCampaignLockAfterCooldown(lockToken, unconfirmedLockCooldown)
		}
		return nil, classifyGoogleAdTextError(ctx, "write", p.ProjectID, p.BriefID, p.CampaignID, existing.Platform, werr)
	}
	msg := "google ads ad text changed"
	if len(t.UpdatedFields) == 0 {
		msg = "google ads ad text already as asked; nothing sent"
	}
	slog.InfoContext(ctx, msg,
		"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", p.CampaignID,
		"platform_campaign_id", existing.PlatformCampaignID, "ad_group_id", t.AdGroupID, "ad_id", t.AdID,
		"ad_type", t.AdType, "updated_fields", strings.Join(t.UpdatedFields, ","))
	out := googleAdTextToAPI(existing, t)
	if len(t.UpdatedFields) > 0 {
		w := googleAdTextReviewWarning
		out.Warning = &w
	}
	return out, nil
}

// googleAdTextToAPI converts the model to the wire shape. Lists are never null; a scalar the
// ad's type does not have is absent.
func googleAdTextToAPI(c *model.Campaign, t *model.GoogleAdText) *briefs.GoogleAdText {
	lines := func(in []model.GoogleAdTextLine) []*briefs.GoogleAdTextLine {
		out := make([]*briefs.GoogleAdTextLine, 0, len(in))
		for _, l := range in {
			line := &briefs.GoogleAdTextLine{Text: l.Text}
			if l.PinnedField != "" {
				pin := l.PinnedField
				line.PinnedField = &pin
			}
			out = append(out, line)
		}
		return out
	}
	has := func(f string) bool {
		for _, e := range t.EditableFields {
			if e == f {
				return true
			}
		}
		return false
	}
	opt := func(f, v string) *string {
		if !has(f) {
			return nil
		}
		return &v
	}
	fields := append([]string{}, t.EditableFields...)
	updated := append([]string{}, t.UpdatedFields...)
	return &briefs.GoogleAdText{
		CampaignID:         c.ID,
		PlatformCampaignID: c.PlatformCampaignID,
		AdGroupID:          t.AdGroupID,
		AdID:               t.AdID,
		AdType:             t.AdType,
		Status:             t.Status,
		AdGroupStatus:      t.AdGroupStatus,
		Editable:           t.Editable,
		EditableFields:     fields,
		Headlines:          lines(t.Headlines),
		Descriptions:       lines(t.Descriptions),
		LongHeadline:       opt("long_headline", t.LongHeadline),
		BusinessName:       opt("business_name", t.BusinessName),
		Path1:              opt("path1", t.Path1),
		Path2:              opt("path2", t.Path2),
		UpdatedFields:      updated,
	}
}

// classifyGoogleAdTextError maps a read or write failure to the declared statuses, as
// classifyBidStrategyError does.
func classifyGoogleAdTextError(ctx context.Context, verb, projectID, briefID, campaignID string, platform model.Provider, err error) error {
	logFields := []any{"project_id", projectID, "brief_id", briefID, "campaign_id", campaignID, "platform", platform, "op", verb}
	failed := googleAdTextReadFailed
	if verb == "write" {
		failed = googleAdTextWriteFailed
	}
	var refused interface{ AdTextRefusalReason() string }
	var unconfirmed interface{ Unconfirmed() bool }
	reason := func() string {
		if errors.As(err, &refused) {
			return ": " + safeErrSummary(errors.New(refused.AdTextRefusalReason()))
		}
		return ""
	}
	switch {
	case errors.Is(err, domain.ErrGoogleAdTextUnsupported):
		return &briefs.BadRequestError{Code: "400", Message: "ad text changes are supported for Google Ads campaigns only"}
	case errors.Is(err, ErrCampaignNotProvisioned):
		return &briefs.ConflictError{Code: "409", Message: "campaign is not fully provisioned — it has no platform campaign id yet"}
	case errors.Is(err, domain.ErrGoogleAdTextRejected):
		slog.InfoContext(ctx, "google ads ad text change refused", append(logFields, "error", safeErrSummary(err))...)
		return &briefs.BadRequestError{Code: "400", Message: "the requested ad text is not accepted" + reason()}
	case errors.Is(err, domain.ErrGoogleAdTextUnwritable):
		slog.WarnContext(ctx, "google ads ad text cannot be changed here", append(logFields, "error", safeErrSummary(err))...)
		return &briefs.ConflictError{Code: "409", Message: "this ad's text cannot be changed here" + reason()}
	case errors.Is(err, domain.ErrPlatformCampaignAbsent):
		slog.WarnContext(ctx, "google ads ad text: google holds no campaign with this id", logFields...)
		return &briefs.NotFoundError{Code: "404", Message: "Google holds no campaign with this id — it may have been deleted upstream"}
	case errors.Is(err, domain.ErrCampaignProvenanceUnknown):
		slog.WarnContext(ctx, "google ads ad text blocked: campaign does not record which customer it was created under",
			append(logFields, "error", safeErrSummary(err))...)
		return &briefs.ConflictError{Code: "409", Message: "this campaign does not record which ad account it was created under, so its ads cannot be used safely — it must be re-dispatched first"}
	case errors.Is(err, ErrCampaignAccountMismatch), errors.Is(err, domain.ErrCampaignAccountMismatch):
		slog.WarnContext(ctx, "google ads ad text blocked: campaign belongs to a different customer than the current connection",
			append(logFields, "error", safeErrSummary(err))...)
		return &briefs.ConflictError{Code: "409", Message: "the campaign belongs to a different ad account than this project's current connection — reconnect the original account"}
	case errors.Is(err, domain.ErrSystemConnectionNotUsable):
		slog.ErrorContext(ctx, "the LF system connection is not usable; google ads ad text calls are failing for every project without its own connection",
			append(logFields, "reason", unusableConnectionReason(err))...)
		return &briefs.InternalServerError{Code: "500", Message: failed}
	case errors.Is(err, domain.ErrSystemConnectionMissing):
		slog.ErrorContext(ctx, "the LF system connection is not installed; google ads ad text calls are failing while force-system mode is on", logFields...)
		return &briefs.InternalServerError{Code: "500", Message: failed}
	case errors.Is(err, domain.ErrNotFound):
		return &briefs.NotFoundError{Code: "404", Message: "this project has no Google Ads connection; connect it first"}
	case errors.Is(err, domain.ErrCredentialDecryptionFailed):
		slog.ErrorContext(ctx, "google ads ad text blocked: stored credentials could not be decrypted",
			"project_id", credentialOwnerProject(err, projectID), "requested_by_project_id", projectID,
			"brief_id", briefID, "campaign_id", campaignID, "platform", platform)
		return &briefs.InternalServerError{Code: "500", Message: failed}
	case errors.Is(err, domain.ErrAccountNotSelected):
		slog.WarnContext(ctx, "google ads ad text blocked: no ad account selected on the connection",
			append(logFields, "reason", unusableConnectionReason(err))...)
		return &briefs.ConflictError{Code: "409", Message: "this project's Google Ads connection has no ad account selected — save one first"}
	case errors.Is(err, domain.ErrConnectionNotUsable):
		slog.WarnContext(ctx, "google ads ad text blocked: the connection is not usable",
			append(logFields, "reason", unusableConnectionReason(err))...)
		return &briefs.ConflictError{Code: "409", Message: "this project's Google Ads connection is not usable — reconnect it first"}
	case verb == "write" && errors.As(err, &unconfirmed) && unconfirmed.Unconfirmed():
		slog.WarnContext(ctx, "google ads ad text change is UNCONFIRMED (Google may or may not reflect it)",
			append(logFields, "error", safeErrSummary(err))...)
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: "the ad text change is unconfirmed — it may or may not have been applied on Google Ads; read the ad again before retrying"}
	default:
		slog.WarnContext(ctx, "google ads ad text call failed upstream", append(logFields, "error", safeErrSummary(err))...)
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: failed}
	}
}
