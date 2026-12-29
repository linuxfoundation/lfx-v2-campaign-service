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

// MetaAdDraftPreviewer is an OPTIONAL dispatcher capability (#1185, Meta only): the platform's preview
// of an ad that does not exist. It creates no campaign, creative or ad; a stored image is uploaded to
// the ad account's library. called is false when nothing was sent to the platform. A request that
// cannot be used is a domain.PreflightRefusal, and no error may carry the preview's address, the ad's
// text or its landing page.
type MetaAdDraftPreviewer interface {
	PreviewMetaAdDraft(ctx context.Context, projectID string, platform model.Provider, brief *model.CampaignBrief, draft model.MetaAdDraft) (res *model.MetaAdPreview, called bool, err error)
}

// PreviewMetaAdDraft runs the preview through the platform's dispatcher, under creativeAddCallTimeout:
// an image upload and one read.
func (o *Orchestrator) PreviewMetaAdDraft(ctx context.Context, projectID string, platform model.Provider, brief *model.CampaignBrief, draft model.MetaAdDraft) (*model.MetaAdPreview, error) {
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", domain.ErrMetaAdSetsUnsupported, platform)
	}
	previewer, ok := d.(MetaAdDraftPreviewer)
	if !ok {
		return nil, fmt.Errorf("%w: %s", domain.ErrMetaAdSetsUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, creativeAddCallTimeout)
	defer cancel()
	start := time.Now()
	res, called, err := previewer.PreviewMetaAdDraft(callCtx, projectID, platform, brief, draft)
	if called {
		o.recordUpstream(ctx, platform, opPreviewMetaAdDraft, start, err)
	}
	if err != nil {
		return nil, err
	}
	if res == nil {
		return nil, fmt.Errorf("%s ad draft previewer returned a nil result with no error", platform)
	}
	return res, nil
}

// PreviewMetaAdDraft implements preview-meta-ad-draft (#1185). It reads the brief and writes nothing to
// LFX. The brief must be approved, as for a create: its landing page and image go to Meta.
func (s *BriefService) PreviewMetaAdDraft(ctx context.Context, p *briefs.PreviewMetaAdDraftPayload) (*briefs.MetaAdDraftPreview, error) {
	if os.Getenv(constants.EnvMetaAdDraftPreviewEnabled) != "true" {
		return nil, &briefs.BadRequestError{Code: "400", Message: "previewing an ad before it is created is disabled on this deployment (" +
			constants.EnvMetaAdDraftPreviewEnabled + " is not \"true\"); ask an operator to enable it"}
	}
	// Repeated for a direct (non-generated) caller; Goa enforces it over HTTP.
	if !model.IsMetaAdPreviewFormat(p.Format) {
		return nil, errMetaAdPreviewFormat()
	}
	briefRepo, _, _, orch, err := s.ready()
	if err != nil {
		return nil, err
	}
	brief, berr := briefRepo.GetBrief(ctx, p.ProjectID, p.BriefID)
	if berr != nil {
		return nil, mapBriefErr(berr)
	}
	if brief.Status != model.BriefApproved {
		return nil, &briefs.BadRequestError{Code: "400", Message: "brief must be approved before previewing an ad"}
	}
	out, perr := orch.PreviewMetaAdDraft(ctx, p.ProjectID, model.ProviderMetaAds, brief, model.MetaAdDraft{
		PrimaryText:  p.PrimaryText,
		Headline:     p.Headline,
		Description:  derefString(p.Description),
		ImageAssetID: derefString(p.ImageAssetID),
		CallToAction: derefString(p.CallToAction),
		Format:       p.Format,
	})
	if perr != nil {
		return nil, s.classifyMetaAdDraftPreviewError(ctx, p.ProjectID, p.BriefID, perr)
	}
	return &briefs.MetaAdDraftPreview{
		Format:       out.Format,
		PreviewURL:   out.URL,
		Width:        out.Width,
		Height:       out.Height,
		ReadAt:       out.ReadAt.UTC().Format(time.RFC3339),
		CacheControl: metaAdPreviewCacheControl,
	}, nil
}

// classifyMetaAdDraftPreviewError maps a failed draft preview. Its own cases come first; the rest are
// the ad-set levers' (classifyMetaAdSetError). Upstream text is logged, never returned.
func (s *BriefService) classifyMetaAdDraftPreviewError(ctx context.Context, projectID, briefID string, perr error) error {
	// Before the refusal check: the dispatcher's busy error also carries a refusal.
	if errors.Is(perr, domain.ErrMetaAdAddBusy) {
		slog.WarnContext(ctx, "meta ad draft preview refused: no asset memory was available",
			"project_id", projectID, "brief_id", briefID, "op", opPreviewMetaAdDraft, "error", safeErrSummary(perr))
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: "this service is busy with other images and videos; retry in a few minutes"}
	}
	if msg, ok := domain.AsPreflightRefusal(perr); ok {
		return &briefs.BadRequestError{Code: "400", Message: msg}
	}
	switch {
	case errors.Is(perr, domain.ErrMetaAdPreviewFormatInvalid):
		return errMetaAdPreviewFormat()
	case errors.Is(perr, domain.ErrMetaAdSetsUnsupported):
		return &briefs.BadRequestError{Code: "400", Message: "previewing a Meta ad is not available on this deployment"}
	case errors.Is(perr, domain.ErrConnectionAbsent):
		return &briefs.NotFoundError{Code: "404", Message: "this project has no Meta connection; connect Meta before previewing an ad"}
	}
	return s.classifyMetaAdSetError(ctx, "preview_draft", projectID, briefID, "", model.ProviderMetaAds, perr)
}
