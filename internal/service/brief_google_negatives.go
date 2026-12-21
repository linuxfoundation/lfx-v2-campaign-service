// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"

	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// GoogleNegativesEditor is an OPTIONAL dispatcher capability (G29, #955, Google Ads only): read a
// campaign's negative keyword criteria and attached shared negative keyword lists, remove negative
// keyword criteria, and attach or detach shared lists. Type-asserted, so a dispatcher without it
// yields ErrGoogleNegativesUnsupported → 400. campaign is the persisted row, so the adapter can
// enforce provenance and the account-identity invariant before Google is contacted.
//
// Both writes return one outcome per requested item, in request order (attaches, then detaches).
type GoogleNegativesEditor interface {
	ReadGoogleNegatives(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign) (*model.GoogleCampaignNegatives, error)
	RemoveGoogleNegativeKeywords(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, criterionIDs []string) ([]model.GoogleNegativeEditOutcome, error)
	ChangeGoogleSharedNegativeLists(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, attach, detach []string) ([]model.GoogleNegativeEditOutcome, error)
}

// Upstream latency labels (recordUpstream).
const (
	opReadGoogleNegatives          = "read_google_negatives"
	opRemoveGoogleNegativeKeywords = "remove_google_negative_keywords"
	opChangeGoogleSharedNegatives  = "change_google_shared_negative_lists"
)

// googleNegativesEditor returns the platform's GoogleNegativesEditor, or ErrGoogleNegativesUnsupported.
func (o *Orchestrator) googleNegativesEditor(platform model.Provider) (GoogleNegativesEditor, error) {
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", domain.ErrGoogleNegativesUnsupported, platform)
	}
	e, ok := d.(GoogleNegativesEditor)
	if !ok {
		return nil, fmt.Errorf("%w: %s", domain.ErrGoogleNegativesUnsupported, platform)
	}
	return e, nil
}

// ReadGoogleNegatives reads a campaign's negatives (G29), with the metrics reads' timeout.
func (o *Orchestrator) ReadGoogleNegatives(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign) (*model.GoogleCampaignNegatives, error) {
	if campaign == nil {
		return nil, ErrCampaignNotProvisioned
	}
	e, err := o.googleNegativesEditor(platform)
	if err != nil {
		return nil, err
	}
	callCtx, cancel := context.WithTimeout(ctx, metricsCallTimeout)
	defer cancel()
	start := time.Now()
	n, rerr := e.ReadGoogleNegatives(callCtx, projectID, platform, campaign)
	o.recordUpstream(ctx, platform, opReadGoogleNegatives, start, rerr)
	if rerr != nil {
		return nil, rerr
	}
	if n == nil {
		return nil, fmt.Errorf("%s negatives reader returned a nil result with no error", platform)
	}
	return n, nil
}

// RemoveGoogleNegativeKeywords removes negative keyword criteria (G29), with the mutation timeout.
// A short outcome slice is UNCONFIRMED: the mutate was already sent when it is detected.
func (o *Orchestrator) RemoveGoogleNegativeKeywords(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, criterionIDs []string) ([]model.GoogleNegativeEditOutcome, error) {
	if campaign == nil {
		return nil, ErrCampaignNotProvisioned
	}
	e, err := o.googleNegativesEditor(platform)
	if err != nil {
		return nil, err
	}
	callCtx, cancel := context.WithTimeout(ctx, toggleCallTimeout)
	defer cancel()
	start := time.Now()
	out, rerr := e.RemoveGoogleNegativeKeywords(callCtx, projectID, platform, campaign, criterionIDs)
	o.recordUpstream(ctx, platform, opRemoveGoogleNegativeKeywords, start, rerr)
	if rerr != nil {
		return nil, rerr
	}
	if len(out) != len(criterionIDs) {
		return nil, &unconfirmedOutcomeCountError{platform: string(platform), got: len(out), want: len(criterionIDs)}
	}
	return out, nil
}

// ChangeGoogleSharedNegativeLists attaches and detaches shared negative keyword lists (G29), with
// the mutation timeout. A short outcome slice is UNCONFIRMED, as for the removal.
func (o *Orchestrator) ChangeGoogleSharedNegativeLists(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, attach, detach []string) ([]model.GoogleNegativeEditOutcome, error) {
	if campaign == nil {
		return nil, ErrCampaignNotProvisioned
	}
	e, err := o.googleNegativesEditor(platform)
	if err != nil {
		return nil, err
	}
	callCtx, cancel := context.WithTimeout(ctx, toggleCallTimeout)
	defer cancel()
	start := time.Now()
	out, rerr := e.ChangeGoogleSharedNegativeLists(callCtx, projectID, platform, campaign, attach, detach)
	o.recordUpstream(ctx, platform, opChangeGoogleSharedNegatives, start, rerr)
	if rerr != nil {
		return nil, rerr
	}
	if len(out) != len(attach)+len(detach) {
		return nil, &unconfirmedOutcomeCountError{platform: string(platform), got: len(out), want: len(attach) + len(detach)}
	}
	return out, nil
}

// googleNegativesCampaign loads the campaign row by the (project, brief, campaign) triple — the
// ownership guard, so only a campaign this service created under this brief is ever addressed —
// and refuses any platform but Google Ads before the orchestrator.
func (s *BriefService) googleNegativesCampaign(ctx context.Context, projectID, briefID, campaignID string) (*model.Campaign, *Orchestrator, error) {
	_, campaignRepo, _, orch, err := s.ready()
	if err != nil {
		return nil, nil, err
	}
	existing, gerr := campaignRepo.GetCampaign(ctx, projectID, briefID, campaignID)
	if gerr != nil {
		return nil, nil, mapBriefErr(gerr)
	}
	if existing.Platform != model.ProviderGoogleAds {
		return nil, nil, &briefs.BadRequestError{Code: "400", Message: "negative keyword removal and shared negative keyword lists apply to Google Ads campaigns only"}
	}
	return existing, orch, nil
}

// GetGoogleCampaignNegatives reads a Google Ads campaign's negative keywords and attached shared
// negative keyword lists (G29, #955). A pure read: never persisted, no flag.
func (s *BriefService) GetGoogleCampaignNegatives(ctx context.Context, p *briefs.GetGoogleCampaignNegativesPayload) (*briefs.GoogleCampaignNegatives, error) {
	existing, orch, err := s.googleNegativesCampaign(ctx, p.ProjectID, p.BriefID, p.CampaignID)
	if err != nil {
		return nil, err
	}
	n, rerr := orch.ReadGoogleNegatives(ctx, p.ProjectID, existing.Platform, existing)
	if rerr != nil {
		return nil, classifyGoogleNegativesError(ctx, p.ProjectID, p.BriefID, p.CampaignID, rerr, "read")
	}
	out := &briefs.GoogleCampaignNegatives{
		CampaignID:          p.CampaignID,
		PlatformCampaignID:  n.PlatformCampaignID,
		NegativeKeywords:    make([]*briefs.GoogleCampaignNegativeKeyword, 0, len(n.NegativeKeywords)),
		SharedNegativeLists: make([]*briefs.GoogleCampaignSharedNegativeList, 0, len(n.SharedNegativeLists)),
	}
	for _, k := range n.NegativeKeywords {
		out.NegativeKeywords = append(out.NegativeKeywords, &briefs.GoogleCampaignNegativeKeyword{CriterionID: k.CriterionID, Text: k.Text, MatchType: k.MatchType})
	}
	for _, l := range n.SharedNegativeLists {
		out.SharedNegativeLists = append(out.SharedNegativeLists, &briefs.GoogleCampaignSharedNegativeList{ResourceName: l.ResourceName, ID: l.ID, Name: l.Name})
	}
	return out, nil
}

// RemoveGoogleNegativeKeywords removes negative keyword criteria from a live Google Ads campaign
// (G29, #955). Like add-negative-keywords it PERSISTS NOTHING, so no If-Match, ETag or index event.
func (s *BriefService) RemoveGoogleNegativeKeywords(ctx context.Context, p *briefs.RemoveGoogleNegativeKeywordsPayload) (*briefs.GoogleNegativeKeywordRemovals, error) {
	existing, orch, err := s.googleNegativesCampaign(ctx, p.ProjectID, p.BriefID, p.CampaignID)
	if err != nil {
		return nil, err
	}
	outcomes, rerr := orch.RemoveGoogleNegativeKeywords(ctx, p.ProjectID, existing.Platform, existing, p.CriterionIds)
	if rerr != nil {
		return nil, classifyGoogleNegativesError(ctx, p.ProjectID, p.BriefID, p.CampaignID, rerr, "remove")
	}
	res := &briefs.GoogleNegativeKeywordRemovals{CampaignID: p.CampaignID, Results: make([]*briefs.GoogleNegativeKeywordRemovalResult, 0, len(outcomes))}
	for _, o := range outcomes {
		res.Results = append(res.Results, &briefs.GoogleNegativeKeywordRemovalResult{CriterionID: o.ID, Outcome: o.Outcome, ErrorCode: optionalString(o.ErrorCode)})
		if o.Outcome == model.KeywordOutcomeApplied {
			res.RemovedCount++
		}
	}
	return res, nil
}

// ChangeGoogleSharedNegativeLists attaches and detaches shared negative keyword lists on a live
// Google Ads campaign (G29, #955). The lists live on the Google Ads customer every foundation
// shares, so the caller must hold global_marketing_ops on the project, exactly as the create path
// requires for sharedNegativeKeywordLists; checked before the dispatcher is reached.
func (s *BriefService) ChangeGoogleSharedNegativeLists(ctx context.Context, p *briefs.ChangeGoogleSharedNegativeListsPayload) (*briefs.GoogleSharedNegativeListChanges, error) {
	existing, orch, err := s.googleNegativesCampaign(ctx, p.ProjectID, p.BriefID, p.CampaignID)
	if err != nil {
		return nil, err
	}
	if len(p.Attach)+len(p.Detach) == 0 {
		return nil, &briefs.BadRequestError{Code: "400", Message: "name at least one shared negative keyword list to attach or detach"}
	}
	// The deployment gate is checked before the role check, so a deployment with the edits off
	// answers 400 "not enabled" without an access-check round trip (the dispatcher checks it too).
	if os.Getenv(constants.EnvGoogleAdsNegativeKeywordRemoveEnabled) != "true" {
		return nil, &briefs.BadRequestError{Code: "400", Message: googleNegativesNotEnabled}
	}
	if err := s.requireGlobalMarketingOps(ctx, p.ProjectID, "sharedNegativeKeywordLists",
		&briefs.ConnServiceUnavailableError{Code: "503", Message: "could not verify the global_marketing_ops role that changing shared negative keyword lists requires; retry"},
		&briefs.ForbiddenError{Code: "403", Message: "shared negative keyword lists belong to the Google Ads account every foundation shares; only global_marketing_ops may attach or detach them"},
	); err != nil {
		return nil, err
	}
	outcomes, rerr := orch.ChangeGoogleSharedNegativeLists(ctx, p.ProjectID, existing.Platform, existing, p.Attach, p.Detach)
	if rerr != nil {
		return nil, classifyGoogleNegativesError(ctx, p.ProjectID, p.BriefID, p.CampaignID, rerr, "change")
	}
	res := &briefs.GoogleSharedNegativeListChanges{CampaignID: p.CampaignID, Results: make([]*briefs.GoogleSharedNegativeListChangeResult, 0, len(outcomes))}
	for _, o := range outcomes {
		res.Results = append(res.Results, &briefs.GoogleSharedNegativeListChangeResult{ResourceName: o.ID, Action: o.Action, Outcome: o.Outcome, ErrorCode: optionalString(o.ErrorCode)})
		if model.NegativeKeywordPresent(o.Outcome) {
			res.AppliedCount++
		}
	}
	return res, nil
}

// googleNegativesNotEnabled is the 400 message when GOOGLE_ADS_NEGATIVE_KEYWORD_REMOVE_ENABLED is off.
const googleNegativesNotEnabled = "negative keyword removal and shared negative keyword list changes are not enabled in this deployment"

// googleNegativesFailed is the one client message per verb for failures an operator cannot act
// on beyond a retry; the specifics go to the log only.
func googleNegativesFailed(verb string) string {
	switch verb {
	case "remove":
		return "the negative keywords could not be removed"
	case "change":
		return "the shared negative keyword lists could not be changed"
	}
	return "the campaign's negatives could not be read"
}

// classifyGoogleNegativesError maps a G29 failure onto this service's error set. The arms and
// their order follow classifyNegativeKeywordError and classifySearchTermsError. Adapter text is
// logged, never returned.
func classifyGoogleNegativesError(ctx context.Context, projectID, briefID, campaignID string, rerr error, verb string) error {
	logFields := []any{"project_id", projectID, "brief_id", briefID, "campaign_id", campaignID, "platform", model.ProviderGoogleAds, "op", verb}
	failed := googleNegativesFailed(verb)
	var unconfirmed interface{ Unconfirmed() bool }
	switch {
	case errors.Is(rerr, domain.ErrGoogleNegativesUnsupported):
		return &briefs.BadRequestError{Code: "400", Message: googleNegativesNotEnabled}
	case errors.Is(rerr, domain.ErrGoogleNegativesInvalid):
		slog.WarnContext(ctx, "google negatives edit refused before anything was written", append(logFields, "error", safeErrSummary(rerr))...)
		return &briefs.BadRequestError{Code: "400", Message: "the request is not valid: name each criterion id or shared negative keyword list once, only negative keywords and attached lists this campaign holds, and only ENABLED negative keyword lists of this campaign's Google Ads account to attach — nothing was changed"}
	case errors.Is(rerr, domain.ErrGoogleSharedNegativeListLimit):
		return &briefs.ConflictError{Code: "409", Message: "the campaign would hold more than 20 shared negative keyword lists — nothing was changed; detach some first"}
	case errors.Is(rerr, ErrCampaignNotProvisioned), errors.Is(rerr, domain.ErrCampaignNotProvisioned):
		return &briefs.ConflictError{Code: "409", Message: "campaign is not fully provisioned — it has no platform campaign id yet"}
	case errors.Is(rerr, domain.ErrCampaignProvenanceUnknown):
		slog.WarnContext(ctx, "google negatives blocked: campaign does not record which customer it was created under", append(logFields, "error", safeErrSummary(rerr))...)
		return &briefs.ConflictError{Code: "409", Message: "this campaign does not record which ad account it was created under, so its negatives cannot be read or changed safely — it must be re-dispatched first"}
	case errors.Is(rerr, ErrCampaignAccountMismatch), errors.Is(rerr, domain.ErrCampaignAccountMismatch):
		slog.WarnContext(ctx, "google negatives blocked: campaign belongs to a different customer than the current connection", append(logFields, "error", safeErrSummary(rerr))...)
		return &briefs.ConflictError{Code: "409", Message: "the campaign belongs to a different ad account than this project's current connection — reconnect the original account first"}
	case errors.Is(rerr, domain.ErrSystemConnectionNotUsable):
		slog.ErrorContext(ctx, "the LF system connection is not usable; google negatives edits are failing for every project without its own connection", append(logFields, "reason", unusableConnectionReason(rerr))...)
		return &briefs.InternalServerError{Code: "500", Message: failed}
	case errors.Is(rerr, domain.ErrSystemConnectionMissing):
		slog.ErrorContext(ctx, "the LF system connection is not installed; google negatives edits are failing while force-system mode is on", logFields...)
		return &briefs.InternalServerError{Code: "500", Message: failed}
	case errors.Is(rerr, domain.ErrCredentialDecryptionFailed):
		slog.ErrorContext(ctx, "google negatives blocked: stored credentials could not be decrypted",
			"project_id", credentialOwnerProject(rerr, projectID), "requested_by_project_id", projectID, "brief_id", briefID, "campaign_id", campaignID)
		return &briefs.InternalServerError{Code: "500", Message: failed}
	case errors.Is(rerr, domain.ErrNotFound):
		return &briefs.NotFoundError{Code: "404", Message: "this project has no Google Ads connection"}
	case errors.Is(rerr, domain.ErrConnectionNotUsable):
		slog.WarnContext(ctx, "google negatives blocked: the connection is not usable", append(logFields, "reason", unusableConnectionReason(rerr))...)
		return &briefs.ConflictError{Code: "409", Message: "this project's Google Ads connection is not usable — check that it is active, complete and has an ad account selected"}
	case errors.As(rerr, &unconfirmed) && unconfirmed.Unconfirmed():
		slog.WarnContext(ctx, "google negatives edit outcome is UNCONFIRMED", append(logFields, "error", safeErrSummary(rerr))...)
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: "the change is unconfirmed — it may or may not have been applied in Google Ads; read the campaign's negatives again before retrying"}
	default:
		slog.WarnContext(ctx, "google negatives failed upstream", append(logFields, "error", safeErrSummary(rerr))...)
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: failed}
	}
}
