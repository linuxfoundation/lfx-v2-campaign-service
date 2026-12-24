// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"fmt"
	"strings"
	"time"

	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// metaAdPreviewCacheControl keeps the preview URL out of every cache: it may grant access to the
// preview.
const metaAdPreviewCacheControl = "no-store"

// MetaAdPreviewer is an OPTIONAL dispatcher capability (#1132, Meta only): read Meta's preview of ONE
// ad of a campaign. A dispatcher without it yields ErrMetaAdSetsUnsupported → 400. A pure read.
//
// Contract: the ad must be proven to be the named ad set's, the campaign's and the connection's
// (domain.ErrMetaAdNotInAdSet otherwise) before its preview is read, and no error may carry the
// preview's address.
type MetaAdPreviewer interface {
	ReadMetaAdPreview(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, adSetID, adID, format string) (*model.MetaAdPreview, error)
}

// ReadMetaAdPreview reads one ad's preview through its dispatcher's MetaAdPreviewer, with
// ReadMetaAds's order: capability first (400), then a row with no platform campaign id (409).
func (o *Orchestrator) ReadMetaAdPreview(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, adSetID, adID, format string) (*model.MetaAdPreview, error) {
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", domain.ErrMetaAdSetsUnsupported, platform)
	}
	previewer, ok := d.(MetaAdPreviewer)
	if !ok {
		return nil, fmt.Errorf("%w: %s", domain.ErrMetaAdSetsUnsupported, platform)
	}
	if campaign == nil || strings.TrimSpace(campaign.PlatformCampaignID) == "" {
		return nil, ErrCampaignNotProvisioned
	}
	callCtx, cancel := context.WithTimeout(ctx, metricsCallTimeout)
	defer cancel()
	start := time.Now()
	out, rerr := previewer.ReadMetaAdPreview(callCtx, projectID, platform, campaign, adSetID, adID, format)
	o.recordUpstream(ctx, platform, opReadMetaAdPreview, start, rerr)
	if rerr != nil {
		return nil, rerr
	}
	if out == nil {
		return nil, fmt.Errorf("%s ad previewer returned a nil result with no error", platform)
	}
	return out, nil
}

// GetMetaAdPreview reads Meta's preview of one ad of a Meta campaign live (get-meta-ad-preview). A
// pure read: nothing is persisted, so there is no If-Match and no ETag. The (project, brief,
// campaign) triple is the ownership guard, as in ListMetaAds.
func (s *BriefService) GetMetaAdPreview(ctx context.Context, p *briefs.GetMetaAdPreviewPayload) (*briefs.MetaAdPreview, error) {
	_, campaignRepo, _, orch, err := s.ready()
	if err != nil {
		return nil, err
	}
	// Repeated for a direct (non-generated) caller; Goa enforces them over HTTP.
	if !metaAdSetIDOK(p.AdSetID) {
		return nil, &briefs.BadRequestError{Code: "400", Message: "ad_set_id must be a Meta ad set id: 1-32 digits without a leading zero"}
	}
	if !metaAdSetIDOK(p.AdID) {
		return nil, &briefs.BadRequestError{Code: "400", Message: "ad_id must be a Meta ad id: 1-32 digits without a leading zero"}
	}
	if !model.IsMetaAdPreviewFormat(p.Format) {
		return nil, errMetaAdPreviewFormat()
	}
	existing, gerr := campaignRepo.GetCampaign(ctx, p.ProjectID, p.BriefID, p.CampaignID)
	if gerr != nil {
		return nil, mapBriefErr(gerr)
	}
	out, rerr := orch.ReadMetaAdPreview(ctx, p.ProjectID, existing.Platform, existing, p.AdSetID, p.AdID, p.Format)
	if rerr != nil {
		return nil, s.classifyMetaAdSetError(ctx, "preview_ad", p.ProjectID, p.BriefID, p.CampaignID, existing.Platform, rerr)
	}
	return &briefs.MetaAdPreview{
		CampaignID:         p.CampaignID,
		PlatformCampaignID: out.PlatformCampaignID,
		AdSetID:            out.AdSetID,
		AdID:               out.AdID,
		Format:             out.Format,
		PreviewURL:         out.URL,
		Width:              out.Width,
		Height:             out.Height,
		ReadAt:             out.ReadAt.UTC().Format(time.RFC3339),
		CacheControl:       metaAdPreviewCacheControl,
	}, nil
}

func errMetaAdPreviewFormat() error {
	return &briefs.BadRequestError{Code: "400", Message: "format must be one of: " + strings.Join(model.MetaAdPreviewFormats(), ", ")}
}
