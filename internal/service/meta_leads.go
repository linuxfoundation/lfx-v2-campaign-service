// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// MetaLeadReader is an OPTIONAL dispatcher capability (#1210, Meta only): the leads people sent through one
// campaign's Instant Forms. A pure read. The leads are personal data: an implementation never logs or
// stores them, and never puts a value of one in an error.
type MetaLeadReader interface {
	ReadMetaLeads(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, r meta.LeadRange) ([]model.MetaLead, error)
}

const (
	opReadMetaLeads = "read_meta_leads"
	// metaLeadsCallTimeout bounds the read: up to two pages of ads, then at least one request for each ad,
	// five at a time. It stays under the server's 120 s write timeout.
	metaLeadsCallTimeout = 90 * time.Second
	// metaLeadsCacheControl keeps personal data out of every cache.
	metaLeadsCacheControl = "no-store"
)

// ReadMetaLeads reads the campaign's leads through its dispatcher.
func (o *Orchestrator) ReadMetaLeads(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, r meta.LeadRange) ([]model.MetaLead, error) {
	reader, ok := o.dispatchers[platform].(MetaLeadReader)
	if !ok {
		return nil, fmt.Errorf("%w: %s", domain.ErrMetaLeadsUnsupported, platform)
	}
	if campaign == nil || strings.TrimSpace(campaign.PlatformCampaignID) == "" {
		return nil, ErrCampaignNotProvisioned
	}
	callCtx, cancel := context.WithTimeout(ctx, metaLeadsCallTimeout)
	defer cancel()
	start := time.Now()
	leads, err := reader.ReadMetaLeads(callCtx, projectID, platform, campaign, r)
	o.recordUpstream(ctx, platform, opReadMetaLeads, start, err)
	return leads, err
}

// metaLeadsEnabled reports whether this deployment opted in to reading leads
// (constants.EnvMetaLeadsEnabled is exactly "true"). Read per call.
func metaLeadsEnabled() bool { return os.Getenv(constants.EnvMetaLeadsEnabled) == "true" }

// metaLeadRange parses the request's range.
func metaLeadRange(from, before *string) (r meta.LeadRange, err error) {
	parse := func(name string, v *string) (t time.Time) {
		if v == nil || err != nil {
			return t
		}
		t, perr := time.Parse(time.RFC3339, *v)
		if perr != nil || t.Unix() <= 0 {
			err = &briefs.BadRequestError{Code: "400", Message: name + " must be an RFC3339 date and time after 1970"}
		}
		return t
	}
	r = meta.LeadRange{From: parse("created_from", from), To: parse("created_before", before)}
	if err == nil && !r.From.IsZero() && !r.To.IsZero() && !r.From.Before(r.To) {
		err = &briefs.BadRequestError{Code: "400", Message: "created_from must be before created_before"}
	}
	return r, err
}

// ListMetaLeads reads the leads of one Meta campaign live (#1210).
//
// ORDER, every step before anything is resolved or sent: the deployment gate (400), the range (400), the
// global_marketing_ops check (403, or 503 when it cannot be made), then the campaign row, whose (project,
// brief, campaign) triple is the ownership guard, then the record of who asked (503 when it cannot be
// written, and nothing is read). The gateway admits campaign_manager to every briefs
// route, so the role check here is the only one that keeps personal data to marketing ops.
func (s *BriefService) ListMetaLeads(ctx context.Context, p *briefs.ListMetaLeadsPayload) (*briefs.MetaLeads, error) {
	if !metaLeadsEnabled() {
		return nil, &briefs.BadRequestError{Code: "400", Message: "reading Meta leads is disabled on this deployment (" +
			constants.EnvMetaLeadsEnabled + " is not \"true\"); use Meta, or ask an operator to enable it"}
	}
	r, err := metaLeadRange(p.CreatedFrom, p.CreatedBefore)
	if err != nil {
		return nil, err
	}
	if err := s.requireGlobalMarketingOps(ctx, p.ProjectID, "list-meta-leads",
		&briefs.ConnServiceUnavailableError{Code: "503", Message: "could not verify the global_marketing_ops role that reading leads requires; retry"},
		&briefs.ForbiddenError{Code: "403", Message: "leads are personal data; reading them requires global_marketing_ops"}); err != nil {
		return nil, err
	}
	_, campaignRepo, _, orch, err := s.ready()
	if err != nil {
		return nil, err
	}
	c, err := campaignRepo.GetCampaign(ctx, p.ProjectID, p.BriefID, p.CampaignID)
	if err != nil {
		return nil, mapBriefErr(err)
	}
	finish, err := beginPlatformAction(ctx, s.platformActionRepo(), model.PlatformAction{ProjectID: p.ProjectID, CampaignID: p.CampaignID,
		Platform: c.Platform, Action: opReadMetaLeads})
	if err != nil {
		return nil, &briefs.ConnServiceUnavailableError{Code: "503", Message: "who asked for these leads could not be recorded, so they were not read. Try again"}
	}
	leads, err := orch.ReadMetaLeads(ctx, p.ProjectID, c.Platform, c, r)
	if err != nil {
		finish(model.PlatformActionFailed, "")
		return nil, s.classifyMetaLeadsError(ctx, p.ProjectID, p.BriefID, p.CampaignID, c.Platform, err)
	}
	finish(model.PlatformActionDone, "")
	slog.InfoContext(ctx, "read meta leads", "project_id", p.ProjectID, "campaign_id", p.CampaignID, "leads", len(leads),
		"created_from", deref(p.CreatedFrom), "created_before", deref(p.CreatedBefore))
	out := &briefs.MetaLeads{CampaignID: p.CampaignID, PlatformCampaignID: c.PlatformCampaignID, CacheControl: metaLeadsCacheControl,
		ReadAt: time.Now().UTC().Format(time.RFC3339), Leads: make([]*briefs.MetaLead, 0, len(leads))}
	for _, l := range leads {
		row := &briefs.MetaLead{ID: l.ID, CreatedAt: l.CreatedAt.UTC().Format(time.RFC3339), AdID: l.AdID, FormID: optionalString(l.FormID),
			Answers: make([]*briefs.MetaLeadAnswer, 0, len(l.Answers)), Consents: make([]*briefs.MetaLeadConsent, 0, len(l.Consents))}
		for _, a := range l.Answers {
			row.Answers = append(row.Answers, &briefs.MetaLeadAnswer{Name: a.Name, Values: append([]string{}, a.Values...)})
		}
		for _, b := range l.Consents {
			row.Consents = append(row.Consents, &briefs.MetaLeadConsent{Key: b.Key, Checked: b.Checked})
		}
		out.Leads = append(out.Leads, row)
	}
	return out, nil
}

// classifyMetaLeadsError maps the read's own refusals, then the ad set levers' connection and ownership arms.
func (s *BriefService) classifyMetaLeadsError(ctx context.Context, projectID, briefID, campaignID string, platform model.Provider, err error) error {
	switch {
	case errors.Is(err, domain.ErrMetaLeadsUnsupported):
		return &briefs.BadRequestError{Code: "400", Message: "leads can be read for Meta campaigns only"}
	case errors.Is(err, ErrCampaignNotProvisioned):
		return &briefs.ConflictError{Code: "409", Message: "campaign is not fully provisioned: it has no platform campaign id yet, so it has no leads"}
	case errors.Is(err, meta.ErrTooManyLeads):
		return &briefs.ConflictError{Code: "409", Message: fmt.Sprintf("more than %d leads match, the most one read returns; ask for a shorter range with created_from and created_before", meta.LeadsMax)}
	case errors.Is(err, meta.ErrTooManyLeadAds), errors.Is(err, meta.ErrTooManyLeadRows):
		return &briefs.ConflictError{Code: "409", Message: "the campaign has more ads or leads than this read goes through; download its leads in Meta"}
	case errors.Is(err, domain.ErrCampaignUpstreamIdentityMismatch):
		slog.WarnContext(ctx, "meta leads blocked: Meta reports an ad of the campaign under another ad account",
			"project_id", projectID, "brief_id", briefID, "campaign_id", campaignID, "error", safeErrSummary(err))
		return &briefs.ConflictError{Code: "409", Message: "Meta reports an ad of this campaign under a different ad account than the one this service recorded, so its leads cannot be read safely"}
	case errors.Is(err, domain.ErrCampaignProvenanceUnknown):
		return &briefs.ConflictError{Code: "409", Message: "this campaign does not record which ad account it was created under, so its leads cannot be read safely; download them in Meta"}
	case errors.Is(err, domain.ErrStoredPlatformIDInvalid):
		return &briefs.ConflictError{Code: "409", Message: "the campaign's stored Meta id is not valid, so its leads cannot be read"}
	case errors.Is(err, domain.ErrConnectionAbsent):
		return &briefs.NotFoundError{Code: "404", Message: "this project has no connection for the campaign's ad platform; connect Meta before reading its leads"}
	case errors.Is(err, context.DeadlineExceeded):
		slog.WarnContext(ctx, "meta leads read ran out of time", "project_id", projectID, "brief_id", briefID, "campaign_id", campaignID)
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: "Meta took too long to return the campaign's leads; try again, or download them in Meta"}
	}
	return s.classifyMetaAdSetError(ctx, "read_leads", projectID, briefID, campaignID, platform, err)
}
