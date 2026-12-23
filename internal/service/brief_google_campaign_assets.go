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

// GoogleCampaignAssetsReader is an OPTIONAL dispatcher capability (C19 / G32, #1069, Google Ads
// only): read a campaign's campaign-level sitelinks, callouts and structured snippets.
// Type-asserted, so a dispatcher without it yields ErrGoogleAssetsUnsupported → 400.
type GoogleCampaignAssetsReader interface {
	ReadGoogleCampaignAssets(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign) (*model.GoogleCampaignAssets, error)
}

// GoogleCampaignAssetsWriter is an OPTIONAL dispatcher capability (C19 / G32, #1069, Google Ads
// only): set a live campaign's sitelinks, callouts and/or snippets and return them as read back.
// The brief supplies the new sitelinks' URL tags. An unconfirmed write carries Unconfirmed()
// true; a refusal carries AssetsRefusalReason() and wraps domain.ErrGoogleAssetsRejected (400)
// or domain.ErrGoogleAssetsUnwritable (409).
type GoogleCampaignAssetsWriter interface {
	WriteGoogleCampaignAssets(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, brief *model.CampaignBrief, change model.GoogleCampaignAssetsChange) (*model.GoogleCampaignAssets, error)
}

// Upstream latency labels (recordUpstream).
const (
	opReadGoogleCampaignAssets  = "read_google_campaign_assets"
	opWriteGoogleCampaignAssets = "write_google_campaign_assets"
)

// ReadCampaignGoogleAssets reads one campaign's sitelinks, callouts and snippets through its
// dispatcher. A pure read, with the metrics timeout.
func (o *Orchestrator) ReadCampaignGoogleAssets(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign) (*model.GoogleCampaignAssets, error) {
	if campaign == nil || strings.TrimSpace(campaign.PlatformCampaignID) == "" {
		return nil, ErrCampaignNotProvisioned
	}
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", domain.ErrGoogleAssetsUnsupported, platform)
	}
	reader, ok := d.(GoogleCampaignAssetsReader)
	if !ok {
		return nil, fmt.Errorf("%w: %s", domain.ErrGoogleAssetsUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, metricsCallTimeout)
	defer cancel()
	start := time.Now()
	st, rerr := reader.ReadGoogleCampaignAssets(callCtx, projectID, platform, campaign)
	o.recordUpstream(ctx, platform, opReadGoogleCampaignAssets, start, rerr)
	if rerr != nil {
		return nil, rerr
	}
	if st == nil {
		return nil, fmt.Errorf("%s campaign assets reader returned a nil result with no error", platform)
	}
	return st, nil
}

// WriteCampaignGoogleAssets routes a sitelink, callout and snippet change to its dispatcher, with
// the toggle timeout (a mutation on a live campaign).
func (o *Orchestrator) WriteCampaignGoogleAssets(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, brief *model.CampaignBrief, change model.GoogleCampaignAssetsChange) (*model.GoogleCampaignAssets, error) {
	if campaign == nil || strings.TrimSpace(campaign.PlatformCampaignID) == "" {
		return nil, ErrCampaignNotProvisioned
	}
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", domain.ErrGoogleAssetsUnsupported, platform)
	}
	writer, ok := d.(GoogleCampaignAssetsWriter)
	if !ok {
		return nil, fmt.Errorf("%w: %s", domain.ErrGoogleAssetsUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, toggleCallTimeout)
	defer cancel()
	start := time.Now()
	st, werr := writer.WriteGoogleCampaignAssets(callCtx, projectID, platform, campaign, brief, change)
	o.recordUpstream(ctx, platform, opWriteGoogleCampaignAssets, start, werr)
	if werr != nil {
		return nil, werr
	}
	if st == nil {
		return nil, fmt.Errorf("%s campaign assets writer returned a nil result with no error", platform)
	}
	return st, nil
}

// googleCampaignAssetsReadFailed is the client message for every failure an operator cannot act
// on beyond a retry; the specifics go to the log only.
const googleCampaignAssetsReadFailed = "the campaign's sitelinks, callouts and snippets could not be read"

// googleCampaignAssetsWriteFailed is the write's counterpart.
const googleCampaignAssetsWriteFailed = "the campaign's sitelinks, callouts and snippets could not be changed; the campaign was not modified"

// GetGoogleCampaignAssets reads a Google Ads campaign's sitelinks, callouts and snippets (C19,
// #1069). A pure read: nothing is written to the platform or persisted.
func (s *BriefService) GetGoogleCampaignAssets(ctx context.Context, p *briefs.GetGoogleCampaignAssetsPayload) (*briefs.GoogleCampaignAssets, error) {
	_, campaignRepo, _, orch, err := s.ready()
	if err != nil {
		return nil, err
	}
	existing, gerr := campaignRepo.GetCampaign(ctx, p.ProjectID, p.BriefID, p.CampaignID)
	if gerr != nil {
		return nil, mapBriefErr(gerr)
	}
	if existing.Platform != model.ProviderGoogleAds {
		return nil, &briefs.BadRequestError{Code: "400", Message: "sitelinks, callouts and snippets apply to Google Ads campaigns only"}
	}
	st, rerr := orch.ReadCampaignGoogleAssets(ctx, p.ProjectID, existing.Platform, existing)
	if rerr != nil {
		return nil, classifyGoogleCampaignAssetsError(ctx, "read", p.ProjectID, p.BriefID, p.CampaignID, existing.Platform, rerr)
	}
	return googleCampaignAssetsToAPI(existing, st), nil
}

// googleCampaignAssetsChange builds the change from the payload. A list left out (nil) keeps its
// type; a list sent, even empty over raw HTTP, or a type named in clear sets it. A type both
// cleared and sent with entries is a 400, as is naming no type.
func googleCampaignAssetsChange(p *briefs.UpdateGoogleCampaignAssetsPayload) (model.GoogleCampaignAssetsChange, error) {
	change := model.GoogleCampaignAssetsChange{Set: map[string]bool{}, Callouts: p.Callouts}
	change.Set["sitelinks"] = p.Sitelinks != nil
	change.Set["callouts"] = p.Callouts != nil
	change.Set["structured_snippets"] = p.StructuredSnippets != nil
	sent := map[string]int{"sitelinks": len(p.Sitelinks), "callouts": len(p.Callouts), "structured_snippets": len(p.StructuredSnippets)}
	for _, t := range p.Clear {
		if sent[t] > 0 {
			return change, fmt.Errorf("send either %s or clear it, not both", t)
		}
		change.Set[t] = true
	}
	if !change.Set["sitelinks"] && !change.Set["callouts"] && !change.Set["structured_snippets"] {
		return change, errors.New("name at least one of sitelinks, callouts, structured_snippets or clear")
	}
	for _, s := range p.Sitelinks {
		if s == nil {
			return change, errors.New("a sitelink entry is null")
		}
		sl := model.GoogleSitelink{Text: s.Text, FinalURL: s.FinalURL}
		if s.Description1 != nil {
			sl.Description1 = *s.Description1
		}
		if s.Description2 != nil {
			sl.Description2 = *s.Description2
		}
		change.Sitelinks = append(change.Sitelinks, sl)
	}
	for _, s := range p.StructuredSnippets {
		if s == nil {
			return change, errors.New("a structured snippet entry is null")
		}
		change.StructuredSnippets = append(change.StructuredSnippets, model.GoogleStructuredSnippet{Header: s.Header, Values: s.Values})
	}
	return change, nil
}

// UpdateGoogleCampaignAssets sets a live Google Ads campaign's sitelinks, callouts and/or
// snippets (C19, #1069). Nothing is persisted on the row, so there is no If-Match, ETag or index
// event; Google's googleAds:mutate is the record. The campaign's write claim is held across the
// links read, the mutate and the re-read, so two changes cannot both plan against the same read;
// a second change while one runs is a retryable 409. Role gating is the gateway's
// (campaign_manager, under /briefs/**).
func (s *BriefService) UpdateGoogleCampaignAssets(ctx context.Context, p *briefs.UpdateGoogleCampaignAssetsPayload) (*briefs.GoogleCampaignAssets, error) {
	briefRepo, campaignRepo, _, orch, err := s.ready()
	if err != nil {
		return nil, err
	}
	change, cerr := googleCampaignAssetsChange(p)
	if cerr != nil {
		return nil, &briefs.BadRequestError{Code: "400", Message: cerr.Error()}
	}
	existing, gerr := campaignRepo.GetCampaign(ctx, p.ProjectID, p.BriefID, p.CampaignID)
	if gerr != nil {
		return nil, mapBriefErr(gerr)
	}
	if existing.Platform != model.ProviderGoogleAds {
		return nil, &briefs.BadRequestError{Code: "400", Message: "sitelinks, callouts and snippets apply to Google Ads campaigns only"}
	}
	// The brief supplies a new sitelink's UTM tags, as at create.
	brief, berr := briefRepo.GetBrief(ctx, p.ProjectID, p.BriefID)
	if berr != nil {
		return nil, mapBriefErr(berr)
	}
	_, lockToken, lerr := campaignRepo.ClaimCampaignVersion(ctx, p.ProjectID, p.BriefID, p.CampaignID, existing.Version)
	if lerr != nil {
		if errors.Is(lerr, domain.ErrPreconditionFailed) {
			// The caller sent no ETag: the row moved between the read and the claim.
			return nil, &briefs.ConflictError{Code: "409", Message: "the campaign changed while this request was being prepared; retry the asset change"}
		}
		return nil, mapBriefErr(lerr)
	}
	releaseNow := true
	defer func() {
		if releaseNow {
			_ = campaignRepo.ReleaseCampaignLock(context.WithoutCancel(ctx), lockToken)
		}
	}()
	st, werr := orch.WriteCampaignGoogleAssets(ctx, p.ProjectID, existing.Platform, existing, brief, change)
	if werr != nil {
		// UNCONFIRMED: the mutate may still land. The claim is held for the cooldown, as the bid
		// and budget writes hold theirs, so a following change cannot plan against a read taken
		// before it lands (a clear that sees nothing to remove, then the add appearing).
		var unconfirmed interface{ Unconfirmed() bool }
		if errors.As(werr, &unconfirmed) && unconfirmed.Unconfirmed() {
			releaseNow = false
			campaignRepo.ReleaseCampaignLockAfterCooldown(lockToken, unconfirmedLockCooldown)
		}
		return nil, classifyGoogleCampaignAssetsError(ctx, "write", p.ProjectID, p.BriefID, p.CampaignID, existing.Platform, werr)
	}
	msg := "google ads campaign assets changed"
	if st.Added+st.Removed == 0 {
		msg = "google ads campaign assets already as asked; nothing sent"
	}
	slog.InfoContext(ctx, msg,
		"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", p.CampaignID,
		"platform_campaign_id", existing.PlatformCampaignID, "sitelinks", len(st.Sitelinks),
		"callouts", len(st.Callouts), "structured_snippets", len(st.StructuredSnippets),
		"added", st.Added, "removed", st.Removed)
	return googleCampaignAssetsToAPI(existing, st), nil
}

// googleCampaignAssetsToAPI converts the model to the wire shape. The lists are never null.
func googleCampaignAssetsToAPI(c *model.Campaign, st *model.GoogleCampaignAssets) *briefs.GoogleCampaignAssets {
	out := &briefs.GoogleCampaignAssets{
		CampaignID:         c.ID,
		PlatformCampaignID: c.PlatformCampaignID,
		ChannelType:        st.ChannelType,
		Sitelinks:          []*briefs.GoogleSitelink{},
		Callouts:           []*briefs.GoogleCallout{},
		StructuredSnippets: []*briefs.GoogleStructuredSnippet{},
		AutomaticLinks:     st.AutomaticLinks,
		Editable:           st.Editable,
		EditableTypes:      append([]string{}, st.EditableTypes...),
		Added:              st.Added,
		Removed:            st.Removed,
	}
	for _, s := range st.Sitelinks {
		out.Sitelinks = append(out.Sitelinks, &briefs.GoogleSitelink{AssetID: s.AssetID, Text: s.Text, Description1: s.Description1,
			Description2: s.Description2, FinalURL: s.FinalURL, Status: s.Status})
	}
	for _, s := range st.Callouts {
		out.Callouts = append(out.Callouts, &briefs.GoogleCallout{AssetID: s.AssetID, Text: s.Text, Status: s.Status})
	}
	for _, s := range st.StructuredSnippets {
		out.StructuredSnippets = append(out.StructuredSnippets, &briefs.GoogleStructuredSnippet{AssetID: s.AssetID, Header: s.Header,
			Values: append([]string{}, s.Values...), Status: s.Status})
	}
	return out
}

// classifyGoogleCampaignAssetsError maps a read or write failure to the declared statuses, as
// classifyGoogleLocationsError does.
func classifyGoogleCampaignAssetsError(ctx context.Context, verb, projectID, briefID, campaignID string, platform model.Provider, err error) error {
	logFields := []any{"project_id", projectID, "brief_id", briefID, "campaign_id", campaignID, "platform", platform, "op", verb}
	failed := googleCampaignAssetsReadFailed
	if verb == "write" {
		failed = googleCampaignAssetsWriteFailed
	}
	var refused interface{ AssetsRefusalReason() string }
	var unconfirmed interface{ Unconfirmed() bool }
	reason := func() string {
		if errors.As(err, &refused) {
			return ": " + safeErrSummary(errors.New(refused.AssetsRefusalReason()))
		}
		return ""
	}
	switch {
	case errors.Is(err, domain.ErrGoogleAssetsUnsupported):
		return &briefs.BadRequestError{Code: "400", Message: "sitelink, callout and snippet changes are supported for Google Ads campaigns only"}
	case errors.Is(err, ErrCampaignNotProvisioned):
		return &briefs.ConflictError{Code: "409", Message: "campaign is not fully provisioned — it has no platform campaign id yet"}
	case errors.Is(err, domain.ErrGoogleAssetsRejected):
		slog.InfoContext(ctx, "google ads campaign assets change refused", append(logFields, "error", safeErrSummary(err))...)
		return &briefs.BadRequestError{Code: "400", Message: "the requested sitelinks, callouts or snippets are not accepted" + reason()}
	case errors.Is(err, domain.ErrGoogleAssetsUnwritable):
		slog.WarnContext(ctx, "google ads campaign assets cannot be changed here", append(logFields, "error", safeErrSummary(err))...)
		return &briefs.ConflictError{Code: "409", Message: "this campaign's sitelinks, callouts and snippets cannot be changed here" + reason()}
	case errors.Is(err, domain.ErrPlatformCampaignAbsent):
		slog.WarnContext(ctx, "google ads campaign assets: google holds no campaign with this id", logFields...)
		return &briefs.NotFoundError{Code: "404", Message: "Google holds no campaign with this id — it may have been deleted upstream"}
	case errors.Is(err, domain.ErrCampaignProvenanceUnknown):
		slog.WarnContext(ctx, "google ads campaign assets blocked: campaign does not record which customer it was created under",
			append(logFields, "error", safeErrSummary(err))...)
		return &briefs.ConflictError{Code: "409", Message: "this campaign does not record which ad account it was created under, so its assets cannot be used safely — it must be re-dispatched first"}
	case errors.Is(err, ErrCampaignAccountMismatch), errors.Is(err, domain.ErrCampaignAccountMismatch):
		slog.WarnContext(ctx, "google ads campaign assets blocked: campaign belongs to a different customer than the current connection",
			append(logFields, "error", safeErrSummary(err))...)
		return &briefs.ConflictError{Code: "409", Message: "the campaign belongs to a different ad account than this project's current connection — reconnect the original account"}
	case errors.Is(err, domain.ErrSystemConnectionNotUsable):
		slog.ErrorContext(ctx, "the LF system connection is not usable; google ads campaign assets calls are failing for every project without its own connection",
			append(logFields, "reason", unusableConnectionReason(err))...)
		return &briefs.InternalServerError{Code: "500", Message: failed}
	case errors.Is(err, domain.ErrSystemConnectionMissing):
		slog.ErrorContext(ctx, "the LF system connection is not installed; google ads campaign assets calls are failing while force-system mode is on", logFields...)
		return &briefs.InternalServerError{Code: "500", Message: failed}
	case errors.Is(err, domain.ErrNotFound):
		return &briefs.NotFoundError{Code: "404", Message: "this project has no Google Ads connection; connect it first"}
	case errors.Is(err, domain.ErrCredentialDecryptionFailed):
		slog.ErrorContext(ctx, "google ads campaign assets blocked: stored credentials could not be decrypted",
			"project_id", credentialOwnerProject(err, projectID), "requested_by_project_id", projectID,
			"brief_id", briefID, "campaign_id", campaignID, "platform", platform)
		return &briefs.InternalServerError{Code: "500", Message: failed}
	case errors.Is(err, domain.ErrAccountNotSelected):
		slog.WarnContext(ctx, "google ads campaign assets blocked: no ad account selected on the connection",
			append(logFields, "reason", unusableConnectionReason(err))...)
		return &briefs.ConflictError{Code: "409", Message: "this project's Google Ads connection has no ad account selected — save one first"}
	case errors.Is(err, domain.ErrConnectionNotUsable):
		slog.WarnContext(ctx, "google ads campaign assets blocked: the connection is not usable",
			append(logFields, "reason", unusableConnectionReason(err))...)
		return &briefs.ConflictError{Code: "409", Message: "this project's Google Ads connection is not usable — reconnect it first"}
	case verb == "write" && errors.As(err, &unconfirmed) && unconfirmed.Unconfirmed():
		slog.WarnContext(ctx, "google ads campaign assets change is UNCONFIRMED (Google may or may not reflect it)",
			append(logFields, "error", safeErrSummary(err))...)
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: "the asset change is unconfirmed — it may or may not have been applied on Google Ads; read the assets again before retrying"}
	default:
		slog.WarnContext(ctx, "google ads campaign assets call failed upstream", append(logFields, "error", safeErrSummary(err))...)
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: failed}
	}
}
