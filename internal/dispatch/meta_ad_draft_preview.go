// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

var _ service.MetaAdDraftPreviewer = (*MetaDispatcher)(nil)

// PreviewMetaAdDraft implements service.MetaAdDraftPreviewer: Meta's preview of an ad that does not
// exist (#1185). The brief gives the event name and the landing page; credentials, the ad account and
// the Page resolve as for a create. called is false when nothing was sent to Meta.
//
// The format, the copy, the button and the brief are checked before any credential work, and the
// stored image is loaded last. A request that cannot be used is a domain.PreflightRefusal; no room
// for the image in the shared asset memory is ErrMetaAdAddBusy.
func (d *MetaDispatcher) PreviewMetaAdDraft(ctx context.Context, projectID string, platform model.Provider, brief *model.CampaignBrief, draft model.MetaAdDraft) (_ *model.MetaAdPreview, called bool, _ error) {
	const op = "preview meta ad draft"
	if brief == nil {
		return nil, false, fmt.Errorf("%s: no brief: %w", op, domain.ErrServiceDefect)
	}
	if !model.IsMetaAdPreviewFormat(draft.Format) {
		return nil, false, fmt.Errorf("%s: %w", op, domain.ErrMetaAdPreviewFormatInvalid)
	}
	if strings.TrimSpace(draft.CallToAction) != "" && os.Getenv(constants.EnvMetaCallToActionEnabled) != "true" {
		return nil, false, domain.PreflightRefusalf("call_to_action is disabled on this deployment (%s is not \"true\"); omit it, or ask an operator to enable it", constants.EnvMetaCallToActionEnabled)
	}
	bf, err := decodeBriefFields(brief)
	if err != nil {
		return nil, false, domain.PreflightRefusalf("the brief's event name or registration URL cannot be read")
	}
	in, err := meta.NormalizeAdAddCampaign(meta.CampaignInput{
		EventName:       bf.EventName,
		EventSlug:       brief.EventSlug,
		RegistrationURL: bf.RegistrationURL,
		HSToken:         bf.HSToken,
		CallToAction:    draft.CallToAction,
	})
	if err != nil {
		return nil, false, metaAdDraftErr(err)
	}
	variant := meta.AdVariant{PrimaryText: draft.PrimaryText, Headline: draft.Headline, Description: draft.Description}
	if err := meta.ValidateAdAddVariant(variant, 1, in.EventName); err != nil {
		return nil, false, metaAdDraftErr(err)
	}

	res, creds, err := d.resolveMetaCredentials(ctx, projectID, platform, d.creds.resolve)
	if err != nil {
		return nil, false, err
	}
	accountID, err := requireMetaAccountID(res, projectID)
	if err != nil {
		return nil, false, err
	}
	if verr := meta.ValidateAccountID(accountID); verr != nil {
		return nil, false, res.systemScoped(fmt.Errorf("%w: %w", domain.ErrConnectionNotUsable, verr))
	}
	pageID := strings.TrimSpace(res.providerConfig["page_id"])
	if meta.ValidatePageID(pageID) != nil {
		return nil, false, res.systemScoped(fmt.Errorf("%w: %w: the meta connection for project %s has no usable page id",
			domain.ErrConnectionNotUsable, domain.ErrProviderConfigInvalid, projectID))
	}

	variant.ImageAssetID = strings.TrimSpace(draft.ImageAssetID)
	resolved, release, err := d.resolveVariantAssets(ctx, brief, []meta.AdVariant{variant})
	defer release()
	if err != nil {
		var busy *assetCapacityError
		if errors.As(err, &busy) {
			return nil, false, fmt.Errorf("%s: %w", op, errors.Join(domain.ErrMetaAdAddBusy, err))
		}
		return nil, false, fmt.Errorf("%s: %w", op, metaAdDraftErr(err))
	}
	// Not cachedMetaClient, whose client carries no Page. A client option from d.opts still wins.
	client := meta.NewClient(meta.Credentials{AccessToken: creds.AccessToken},
		meta.AccountConfig{AccountID: accountID, PageID: pageID, Label: res.label},
		append([]meta.Option{meta.WithSingleImageUpload()}, d.opts...)...)
	preview, err := client.PreviewDraftAd(ctx, in, resolved[0], draft.Format)
	if err != nil {
		return nil, true, err
	}
	return &model.MetaAdPreview{Format: draft.Format, URL: preview.URL, Width: preview.Width, Height: preview.Height,
		ReadAt: settingsNow(d.settingsNow)}, true, nil
}

// metaAdDraftErr puts a refusal of the create's checks in this endpoint's words. Any other error is
// returned as it is.
func metaAdDraftErr(err error) error {
	if _, ok := domain.AsPreflightRefusal(err); !ok {
		return err
	}
	return domain.PreflightRefusalf("%s", strings.ReplaceAll(metaAdAddText(err), "metaConfig.callToAction", "call_to_action"))
}
