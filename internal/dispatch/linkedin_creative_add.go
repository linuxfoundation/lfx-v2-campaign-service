// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/linkedin"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
)

var _ service.LinkedInCreativeAdder = (*LinkedInDispatcher)(nil)

// AddLinkedInCreative implements service.LinkedInCreativeAdder: add ONE creative to a LinkedIn
// campaign this service created (cs#1035, LinkedIn brief item LC2). It follows the end-date lever
// (WriteSchedule): it reads first, sends every write once and reports an unclear result as
// unconfirmed.
//
// ORDER, every step before the first write:
//
//  1. The stored campaign id must be valid; an ADOPTED row is refused (ErrLinkedInCreativeAdopted,
//     409); a replaced creative id must have a creative id's shape (ErrLinkedInCreativeInvalid, 400).
//  2. The row's config snapshot decides the format: only a single image / article create (format ""
//     or single_image) can take a creative here, a video one if its variants were videos
//     (ErrLinkedInCreativeAddUnfit, 409, for text, carousel, document, boost or an unreadable
//     snapshot). A lead gen create's form and button are rebuilt from it (linkedinLeadGen, with the
//     new variant, so a call to action on it is refused as the create refuses one).
//  3. The new creative's request shape: the video and thumbnail (#1059) gates and asset-id shapes
//     (checkLinkedInVideoVariants), the brief's registration URL, and the copy, image and name
//     rules of the create (linkedin.ValidateCreativeAdd), all ErrLinkedInCreativeAddInvalid (400).
//  4. A stored image, video or video thumbnail (#1059) is resolved for THIS brief and checked
//     (resolveLinkedInImages).
//  5. Credentials, provenance (verifyLinkedInAccountMatch) and the connection's org (the dark post's
//     author).
//  6. The campaign is READ (GetCampaignSettings): it must be under the connection's account and
//     fit the creative (linkedin.CheckCreativeAddFit). A replaced creative is READ and must be this
//     campaign's and not archived, cancelled or removed (LC1's rules). The campaign's creatives
//     are counted for the new one's variant number.
//
// Then linkedin.AddCreative creates the dark post and the DRAFT creative; with add.Activate one
// intendedStatus ACTIVE is sent (SetCreativeIntendedStatus, LC1's write). A failure at or after the
// first write is a *model.LinkedInCreativeAddWriteError naming what exists.
func (d *LinkedInDispatcher) AddLinkedInCreative(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, brief *model.CampaignBrief, add model.LinkedInCreativeAdd) (*model.LinkedInCreativeAddResult, error) {
	const op = "add linkedin creative"
	if campaign == nil || linkedin.ValidateCampaignID(campaign.PlatformCampaignID) != nil {
		return nil, fmt.Errorf("%s: the campaign's stored platform id is not a valid LinkedIn campaign id: %w", op, domain.ErrStoredPlatformIDInvalid)
	}
	if brief == nil {
		return nil, fmt.Errorf("%s: no brief: %w", op, domain.ErrServiceDefect)
	}
	if linkedInAdopted(campaign) {
		return nil, fmt.Errorf("%s: campaign %s was ADOPTED: %w", op, campaign.PlatformCampaignID, domain.ErrLinkedInCreativeAdopted)
	}
	if add.ReplacesCreativeID != "" {
		if err := linkedin.ValidateCreativeID(add.ReplacesCreativeID); err != nil {
			return nil, fmt.Errorf("%s: %w", op, errors.Join(domain.ErrLinkedInCreativeInvalid, err))
		}
	}

	snap, video, err := linkedInCreativeAddSnapshot(campaign)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	variant := linkedin.CreativeVariant{
		IntroText:    add.IntroText,
		Headline:     add.Headline,
		Description:  add.Description,
		CallToAction: add.CallToAction,
		Name:         add.Name,
		ImageAssetID: strings.TrimSpace(add.ImageAssetID),
		VideoAssetID: strings.TrimSpace(add.VideoAssetID),
		// #1059: checked by checkLinkedInVideoVariants (flag, shape) and resolved with the video.
		ThumbnailAssetID: strings.TrimSpace(add.ThumbnailAssetID),
		// #1068: likewise for the video's captions.
		CaptionsAssetID: strings.TrimSpace(add.CaptionsAssetID),
	}
	// The create's gates refuse a disabled feature as the REQUEST's (omit it); here the campaign's
	// own record is what needs the feature, so a gate turned off since the create is the campaign's.
	if snap.Objective == linkedinObjectiveLeadGeneration && !linkedinLeadGenEnabled() {
		return nil, fmt.Errorf("%s: %w", op, errors.Join(domain.ErrLinkedInCreativeAddUnfit,
			domain.PreflightRefusalf("this is a lead generation campaign, and its creatives need LINKEDIN_ADS_LEAD_GEN_ENABLED, which is off on this deployment; add the creative in LinkedIn Campaign Manager, or ask an operator to enable it")))
	}
	if video && !linkedinVideoEnabled() {
		return nil, fmt.Errorf("%s: %w", op, errors.Join(domain.ErrLinkedInCreativeAddUnfit,
			domain.PreflightRefusalf("this is a video campaign, and its creatives need LINKEDIN_ADS_VIDEO_ENABLED, which is off on this deployment; add the creative in LinkedIn Campaign Manager, or ask an operator to enable it")))
	}
	cfg := linkedinConfig{Variants: []linkedin.CreativeVariant{variant}, Objective: snap.Objective,
		LeadGenForm: snap.LeadGenForm, LeadGenCallToAction: snap.LeadGenCallToAction, Format: snap.Format}
	leadGen, err := linkedinLeadGen(cfg, linkedin.DeliveryOptions{})
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, errors.Join(domain.ErrLinkedInCreativeAddInvalid, err))
	}
	if snap.Objective == linkedinObjectiveLeadGeneration && leadGen == nil {
		return nil, fmt.Errorf("%s: %w", op, errors.Join(domain.ErrLinkedInCreativeAddUnfit,
			domain.PreflightRefusalf("the campaign is a lead generation campaign whose record names no Lead Gen Form, so the new creative's button cannot be set")))
	}
	if err := checkLinkedInVideoVariants(cfg); err != nil {
		return nil, fmt.Errorf("%s: %w", op, errors.Join(domain.ErrLinkedInCreativeAddInvalid, err))
	}
	bf, err := decodeBriefFields(brief)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, errors.Join(domain.ErrLinkedInCreativeAddInvalid, err))
	}
	if bf.RegistrationURL == "" {
		return nil, fmt.Errorf("%s: %w", op, errors.Join(domain.ErrLinkedInCreativeAddInvalid,
			domain.PreflightRefusalf("the brief has no registration URL, which is the new creative's landing page")))
	}
	// The copy, name and call to action are checked before any asset is loaded or LinkedIn is
	// read (textOnly drops the asset ids; AddCreative checks the whole creative again, with the
	// loaded assets, before its first request). The kind check is the format's.
	if err := linkedin.ValidateCreativeAdd(linkedin.CreativeAddInput{CampaignID: campaign.PlatformCampaignID, VariantIndex: 1,
		Variant: textOnly(variant), LeadGen: leadGen}); err != nil {
		return nil, fmt.Errorf("%s: %w", op, errors.Join(domain.ErrLinkedInCreativeAddInvalid, err))
	}
	switch {
	case video && variant.VideoAssetID == "":
		return nil, fmt.Errorf("%s: %w", op, errors.Join(domain.ErrLinkedInCreativeAddInvalid,
			domain.PreflightRefusalf("this is a video campaign (format SINGLE_VIDEO), which takes only a video creative; supply video_asset_id")))
	case !video && variant.VideoAssetID != "":
		return nil, fmt.Errorf("%s: %w", op, errors.Join(domain.ErrLinkedInCreativeAddInvalid,
			domain.PreflightRefusalf("this campaign is not a video campaign, so it cannot take a video creative; supply an image instead")))
	}

	media, release, err := d.resolveLinkedInImages(ctx, brief, &cfg)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, linkedInAddAssetErr(err))
	}
	defer release()
	variant = cfg.Variants[0]

	res, creds, err := d.resolveLinkedInCredentials(ctx, projectID, platform, d.creds.existingResolver(linkedInCreationAccountID(campaign)))
	if err != nil {
		return nil, err
	}
	accountID := strings.TrimSpace(res.accountID)
	if !linkedin.ValidAccountID(accountID) {
		return nil, linkedinAccountIDUnusable(res, projectID, op)
	}
	if err := verifyLinkedInAccountMatch(op, campaign, accountID); err != nil {
		return nil, err
	}
	orgID := strings.TrimSpace(res.providerConfig["org_id"])
	if orgID == "" {
		return nil, fmt.Errorf("%s: %w", op, errors.Join(domain.ErrConnectionNotUsable, linkedInMissingOrgIDRefusal(res)))
	}
	// Not the cached lever client: that one carries no org, and the dark post needs it as author.
	client := linkedin.NewClient(linkedinCredentials(creds, linkedinConnectionLabel(res), linkedinConnID(res)), linkedin.RuntimeConfig{
		DefaultAccountID: accountID,
		DefaultOrgID:     orgID,
		Accounts:         []linkedin.Account{{AccountID: accountID, OrgID: orgID, Label: res.label}},
	}, append([]linkedin.Option{
		// The create's processing waits are sized for its two-minute provider call; this one runs
		// on the request (creativeAddCallTimeout), so its waits leave room for the writes
		// (linkedin.CreativeAddWriteReserve). A client option from d.opts still wins.
		linkedin.WithImagePolling(0, linkedInAddImageWait),
		linkedin.WithVideoPolling(0, linkedInAddVideoWait),
	}, d.opts...)...)
	readFailed := func(what string, rerr error) error {
		werr := fmt.Errorf("%s: %s: %w (nothing was changed)", op, what, rerr)
		if linkedinConnectionDefect(rerr) {
			return res.systemScoped(linkedinExpiry(werr))
		}
		return werr
	}

	campaignID := campaign.PlatformCampaignID
	current, err := client.GetCampaignSettings(ctx, campaignID)
	if err != nil {
		return nil, readFailed("read campaign", err)
	}
	if current == nil {
		return nil, fmt.Errorf("%w: linkedin campaign %s", domain.ErrPlatformCampaignAbsent, campaignID)
	}
	if current.AccountID != "" && current.AccountID != accountID {
		return nil, fmt.Errorf("%s: campaign %s is reported under ad account %s, not the connection's account %s: %w",
			op, campaignID, current.AccountID, accountID, domain.ErrCampaignAccountMismatch)
	}
	if err := linkedin.CheckCreativeAddFit(current, video, leadGen != nil); err != nil {
		return nil, fmt.Errorf("%s: %w", op, errors.Join(domain.ErrLinkedInCreativeAddUnfit, domain.PreflightRefusalf("%s", strings.TrimPrefix(err.Error(), linkedin.ErrCreativeAddUnfit.Error()+": "))))
	}
	if add.ReplacesCreativeID != "" {
		state, err := client.GetCreativeState(ctx, add.ReplacesCreativeID)
		if err != nil {
			return nil, readFailed("read the creative to replace", err)
		}
		if state.AccountID != "" && state.AccountID != accountID {
			return nil, fmt.Errorf("%s: creative %s is reported under ad account %s, not the connection's account %s: %w",
				op, add.ReplacesCreativeID, state.AccountID, accountID, domain.ErrCampaignAccountMismatch)
		}
		if state.CampaignID != campaignID {
			return nil, fmt.Errorf("%s: creative %s is reported under campaign %q, not %s: %w",
				op, add.ReplacesCreativeID, state.CampaignID, campaignID, domain.ErrLinkedInCreativeNotInCampaign)
		}
		switch state.IntendedStatus {
		case linkedin.StatusActive, linkedin.StatusPaused, linkedin.StatusDraft:
		case linkedin.StatusArchived, linkedin.StatusCanceled, linkedin.StatusPendingDeletion, linkedin.StatusRemoved:
			return nil, fmt.Errorf("%s: creative %s is %s: %w", op, add.ReplacesCreativeID, state.IntendedStatus, domain.ErrLinkedInCreativeUnwritable)
		default:
			return nil, fmt.Errorf("%s: creative %s reports an intendedStatus this service does not recognise; nothing was changed", op, add.ReplacesCreativeID)
		}
	}
	count, err := client.CountCampaignCreatives(ctx, campaignID)
	if err != nil {
		return nil, readFailed("count the campaign's creatives", err)
	}
	campaignName := campaign.CampaignName
	if current.Name != nil && strings.TrimSpace(*current.Name) != "" {
		campaignName = *current.Name
	}

	out, err := client.AddCreative(ctx, linkedin.CreativeAddInput{
		CampaignID:      campaignID,
		CampaignName:    campaignName,
		EventName:       bf.EventName,
		RegistrationURL: bf.RegistrationURL,
		HSToken:         bf.HSToken,
		VariantIndex:    count + 1,
		Variant:         variant,
		Images:          media.images,
		Videos:          media.videos,
		VideoThumbnails: media.thumbnails,
		VideoCaptions:   media.captions,
		Video:           video,
		LeadGen:         leadGen,
	})
	if err != nil {
		var ae *linkedin.CreativeAddError
		switch {
		case errors.As(err, &ae):
			return nil, model.NewLinkedInCreativeAddWriteError(ae.PostURN, "", ae.Unconfirmed, false, err)
		case errors.Is(err, linkedin.ErrCreativeAddNoTime):
			return nil, fmt.Errorf("%s: %w", op, errors.Join(domain.ErrLinkedInCreativeAddNoTime, err))
		case errors.Is(err, linkedin.ErrCreativeAddInvalid):
			return nil, fmt.Errorf("%s: %w", op, errors.Join(domain.ErrLinkedInCreativeAddInvalid, err))
		case linkedinConnectionDefect(err):
			return nil, res.systemScoped(linkedinExpiry(fmt.Errorf("%s: %w", op, err)))
		}
		return nil, fmt.Errorf("%s: nothing was created: %w", op, err)
	}
	result := &model.LinkedInCreativeAddResult{CreativeID: out.CreativeID, PostURN: out.PostURN, IntendedStatus: linkedin.StatusDraft}
	if !add.Activate {
		return result, nil
	}
	if werr := client.SetCreativeIntendedStatus(ctx, out.CreativeID, linkedin.StatusActive); werr != nil {
		return nil, model.NewLinkedInCreativeAddWriteError(out.PostURN, out.CreativeID, false, linkedin.IsOutcomeUnconfirmed(werr), werr)
	}
	result.IntendedStatus = linkedin.StatusActive
	return result, nil
}

// linkedInAddImageWait and linkedInAddVideoWait bound the add's media processing waits. With the
// uploads (a video's thumbnail PUT, #1059, included: it runs before finalizeUpload, outside the
// wait) they must leave linkedin.CreativeAddWriteReserve of creativeAddCallTimeout for the writes.
const (
	linkedInAddImageWait = 25 * time.Second
	linkedInAddVideoWait = 35 * time.Second
)

// textOnly is v without its stored-asset ids, so the pre-load ValidateCreativeAdd checks its copy,
// name and call to action, not whether an asset map holds them.
func textOnly(v linkedin.CreativeVariant) linkedin.CreativeVariant {
	v.ImageAssetID = ""
	v.VideoAssetID = ""
	v.ThumbnailAssetID = ""
	v.CaptionsAssetID = ""
	return v
}

// linkedInCreativeAddSnapshot reads the row's config snapshot (the validated linkedinConfig the
// create stored) and returns it with whether the campaign is a video one. Only a single image /
// article create can take a creative here; every other format, and a snapshot that cannot be read,
// is ErrLinkedInCreativeAddUnfit.
func linkedInCreativeAddSnapshot(campaign *model.Campaign) (linkedinConfig, bool, error) {
	var snap linkedinConfig
	if len(campaign.ConfigSnapshot) == 0 || json.Unmarshal(campaign.ConfigSnapshot, &snap) != nil {
		return snap, false, errors.Join(domain.ErrLinkedInCreativeAddUnfit,
			domain.PreflightRefusalf("the campaign's recorded configuration cannot be read, so its ad format cannot be established; add the creative in LinkedIn Campaign Manager"))
	}
	format, err := linkedin.NormalizeFormat(snap.Format)
	if err != nil || format != linkedin.FormatSingleImage {
		return snap, false, errors.Join(domain.ErrLinkedInCreativeAddUnfit,
			domain.PreflightRefusalf("the campaign was created with ad format %s; only a single image, article or video campaign can take a new creative here", domain.CallerValue(snap.Format)))
	}
	video := len(snap.Variants) > 0 && strings.TrimSpace(snap.Variants[0].VideoAssetID) != ""
	return snap, video, nil
}

// linkedInAddAssetErr marks a stored-asset refusal as the request's (400); a failed read stays as
// it is (503).
func linkedInAddAssetErr(err error) error {
	var refusal *domain.PreflightRefusal
	if errors.As(err, &refusal) {
		return errors.Join(domain.ErrLinkedInCreativeAddInvalid, err)
	}
	return err
}
