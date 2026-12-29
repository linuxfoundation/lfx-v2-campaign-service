// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

var _ service.MetaAdAdder = (*MetaDispatcher)(nil)

const opAddMetaAd = "add meta ad"

// metaAddVideoWait bounds the wait for a new video's processing. It runs on the request
// (creativeAddCallTimeout), and prepareVideos shortens it further to keep time for the writes.
const metaAddVideoWait = 35 * time.Second

// AddMetaAd implements service.MetaAdAdder: add ONE ad to the ad set this service created for a Meta
// campaign (#1105), or to the one of several that add.AdSetID names (#1163). It reads first, sends every write once and reports an unclear result as
// unconfirmed.
//
// ORDER, every step before the first write:
//
//  1. The stored campaign id must be valid (409). A row that records no ad set was ADOPTED or never
//     fully created: ErrMetaAdAddUnfit (409). A replaced ad id must have an ad id's shape
//     (ErrMetaAdInvalid, 400).
//  2. The row's config snapshot gives the settings the create put on every creative (metaAdAddSnapshot).
//     A carousel, a boost, a dynamic creative, or a snapshot that cannot be read, is ErrMetaAdAddUnfit.
//  3. The new ad's shape by the create's rules (checkMetaVideoVariants, meta.ValidateAdAddVariant)
//     and the brief's event name and registration URL: ErrMetaAdAddInvalid (400).
//  4. The stored image or video is resolved for THIS brief (resolveVariantAssets). No room for it in
//     the shared asset memory is ErrMetaAdAddBusy (503).
//  5. openMetaAdSet: provenance, credentials, the connection's account, and the campaign and the
//     recorded ad set as Meta reports them. Neither may be DELETED or ARCHIVED, and the campaign's
//     objective must be the one the snapshot was created with. For a video, the ad set's placements
//     are read too: the right column alone is ErrMetaAdAddInvalid (400).
//  6. A replaced ad is READ and must be an ad of that ad set, campaign and account, not DELETED or
//     ARCHIVED.
//  7. The ad set's ads are counted for the new one's variant number, and the campaign's Instant Form,
//     if any, is read as the create reads it.
//
// Then meta.AddAd uploads the media and creates the creative and the PAUSED ad; with add.Activate one
// status ACTIVE is sent (UpdateAdStatusOnce, the per-ad lever's write). A failure at or after the
// first write is a *model.MetaAdAddWriteError naming what exists.
func (d *MetaDispatcher) AddMetaAd(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, brief *model.CampaignBrief, add model.MetaAdAdd) (*model.MetaAdAddResult, error) {
	const op = opAddMetaAd
	if campaign == nil || meta.ValidateCampaignID(campaign.PlatformCampaignID) != nil {
		return nil, fmt.Errorf("%s: the campaign's stored platform id is not a canonical Meta campaign id: %w", op, domain.ErrStoredPlatformIDInvalid)
	}
	if brief == nil {
		return nil, fmt.Errorf("%s: no brief: %w", op, domain.ErrServiceDefect)
	}
	adSetID, reason, cause := metaAdSetForEdit(campaign, add.AdSetID, "set of ads")
	if reason != "" {
		return nil, metaAdAddUnfit(reason, cause)
	}
	if adSetID == "" {
		return nil, metaAdAddUnfit("this campaign records no ad set created here (it was adopted or never fully created); add the ad in Meta Ads Manager", nil)
	}
	if add.ReplacesAdID != "" {
		if err := meta.ValidateAdID(add.ReplacesAdID); err != nil {
			return nil, fmt.Errorf("%s: %w", op, errors.Join(domain.ErrMetaAdInvalid, err))
		}
	}
	snap, err := metaAdAddSnapshot(campaign)
	if err != nil {
		return nil, err
	}

	variant := meta.AdVariant{
		PrimaryText:  add.PrimaryText,
		Headline:     add.Headline,
		Description:  add.Description,
		ImageAssetID: strings.TrimSpace(add.ImageAssetID),
		VideoAssetID: strings.TrimSpace(add.VideoAssetID),
	}
	if err := checkMetaVideoVariants(metaConfig{Variants: []meta.AdVariant{variant}, LeadFormID: snap.LeadFormID}); err != nil {
		return nil, metaAdAddInvalid(err)
	}
	if err := checkMetaAdAddGoal(campaign, adSetID, variant); err != nil {
		return nil, err
	}
	// An Instagram chat ad has no link to take an image from (meta.CheckMessageCreatives).
	if strings.EqualFold(strings.TrimSpace(snap.MessageApp), meta.MessageAppInstagram) && variant.ImageAssetID == "" && variant.VideoAssetID == "" {
		return nil, metaAdAddInvalid(domain.PreflightRefusalf("this campaign's ads open an Instagram chat and have no link to take an image from; set image_asset_id or video_asset_id"))
	}
	bf, err := decodeBriefFields(brief)
	if err != nil {
		return nil, metaAdAddInvalid(domain.PreflightRefusalf("the brief's event name or registration URL cannot be read"))
	}
	settings, err := meta.NormalizeAdAddCampaign(meta.CampaignInput{
		EventName:       bf.EventName,
		EventSlug:       brief.EventSlug,
		RegistrationURL: bf.RegistrationURL,
		HSToken:         bf.HSToken,
		Objective:       snap.Objective,
		Placements:      metaPlacements(snap),
		InstagramUserID: snap.InstagramUserID,

		PartnerPageID:          snap.PartnerPageID,
		PartnerInstagramUserID: snap.PartnerInstagramUserID,

		LeadFormID:         snap.LeadFormID,
		CallPhoneNumber:    snap.CallPhoneNumber,
		MessageApp:         snap.MessageApp,
		CallToAction:       snap.CallToAction,
		CreativeEnrollment: metaCreativeEnrollment(snap),
	})
	if err != nil {
		return nil, metaAdAddErr(err)
	}
	// The copy is checked before any asset is loaded or Meta is read; AddAd checks the whole ad again,
	// with its media and its real number, before its first request.
	copyOnly := variant
	copyOnly.ImageAssetID, copyOnly.VideoAssetID = "", ""
	if err := meta.ValidateAdAddVariant(copyOnly, 1, settings.EventName); err != nil {
		return nil, metaAdAddErr(err)
	}
	resolvedVariants, release, err := d.resolveVariantAssets(ctx, brief, []meta.AdVariant{variant})
	defer release()
	if err != nil {
		var busy *assetCapacityError
		if errors.As(err, &busy) {
			return nil, fmt.Errorf("%s: %w", op, errors.Join(domain.ErrMetaAdAddBusy, err))
		}
		var refusal *domain.PreflightRefusal
		if errors.As(err, &refusal) {
			return nil, metaAdAddInvalid(err)
		}
		return nil, fmt.Errorf("%s: %w", op, err)
	}

	target, err := d.openMetaAdSet(ctx, projectID, platform, campaign, metaAdSetEdit{op: op, what: "set of ads", adSetID: adSetID, refuse: metaAdAddUnfit})
	if err != nil {
		return nil, err
	}
	if reason, cause := metaClosedStatus(target.settings, "set of ads"); reason != "" {
		return nil, metaAdAddUnfit(reason, cause)
	}
	if err := checkMetaAdAddObjective(target.settings, snap); err != nil {
		return nil, err
	}
	if variant.VideoAssetID != "" {
		// Read live: the snapshot can be replaced (update-campaign) and the placements edited in Meta.
		targeting, err := target.client.GetAdSetTargeting(ctx, target.adSetID)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", op, err)
		}
		if targeting.OnlyRightColumn() {
			return nil, metaAdAddInvalid(domain.PreflightRefusalf("this campaign runs only in Facebook's right column, where Meta does not accept a video ad on its own; add an image ad"))
		}
	}
	pageID := strings.TrimSpace(target.res.providerConfig["page_id"])
	if err := meta.ValidatePageID(pageID); err != nil {
		return nil, target.res.systemScoped(fmt.Errorf("%w: %w: %s: the meta connection for project %s has no usable page id",
			domain.ErrConnectionNotUsable, domain.ErrProviderConfigInvalid, op, projectID))
	}
	if add.ReplacesAdID != "" {
		if err := checkMetaReplacedAd(ctx, target, campaign, add.ReplacesAdID); err != nil {
			return nil, err
		}
	}
	count, truncated, err := target.client.CountAdSetAds(ctx, target.adSetID, campaign.PlatformCampaignID, target.accountID)
	if err != nil {
		if errors.Is(err, meta.ErrAdAccountMismatch) {
			return nil, fmt.Errorf("%s: %w", op, errors.Join(domain.ErrCampaignUpstreamIdentityMismatch, err))
		}
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	if truncated {
		return nil, metaAdAddUnfit(fmt.Sprintf("the ad set already holds more than %d ads; add the ad in Meta Ads Manager", count), nil)
	}

	// Not the cached lever client: that one carries no Page, and the creative needs it.
	client := meta.NewClient(meta.Credentials{AccessToken: target.creds.AccessToken},
		meta.AccountConfig{AccountID: target.accountID, PageID: pageID, Label: target.res.label},
		// A client option from d.opts still wins.
		append([]meta.Option{meta.WithVideoPolling(0, metaAddVideoWait), meta.WithSingleImageUpload()}, d.opts...)...)
	if err := client.CheckAdAddLeadForm(ctx, settings.LeadFormID); err != nil {
		return nil, metaAdAddErr(err)
	}

	out, err := client.AddAd(ctx, meta.AdAddInput{
		Campaign:      settings,
		Variant:       resolvedVariants[0],
		AdSetID:       target.adSetID,
		VariantNumber: count + 1,
	})
	if err != nil {
		return nil, metaAdAddErr(err)
	}
	result := &model.MetaAdAddResult{AdSetID: target.adSetID, AdID: out.AdID, CreativeID: out.CreativeID, VideoID: out.VideoID, Status: meta.StatusPaused}
	if !add.Activate {
		return result, nil
	}
	if werr := client.UpdateAdStatusOnce(ctx, out.AdID, meta.StatusActive); werr != nil {
		return nil, model.NewMetaAdAddWriteError(model.MetaAdAddWriteError{
			Stage:       model.MetaAdAddActivate,
			Unconfirmed: meta.ClassifyAdSetWrite(werr) == meta.AdSetWriteUnconfirmed,
			VideoID:     out.VideoID, CreativeID: out.CreativeID, AdID: out.AdID,
		}, meta.AdAddSafeError(werr))
	}
	result.Status = meta.StatusActive
	return result, nil
}

// checkMetaReplacedAd reads the ad to replace, by the per-ad lever's ownership rules
// (ToggleMetaAdStatus) and narrowed to the recorded ad set.
func checkMetaReplacedAd(ctx context.Context, target *metaAdSetTarget, campaign *model.Campaign, adID string) error {
	const op = opAddMetaAd
	state, err := target.client.GetAdState(ctx, adID)
	if err != nil {
		return fmt.Errorf("%s: read the ad to replace: %w", op, err)
	}
	if state.AdSetID != target.adSetID || state.CampaignID != campaign.PlatformCampaignID ||
		normalizeMetaAccountID(state.AccountID) != normalizeMetaAccountID(target.accountID) {
		return fmt.Errorf("%s: ad %s is reported under ad set %s / campaign %s / account %s, not %s / %s / %s: %w", op, adID,
			state.AdSetID, state.CampaignID, state.AccountID, target.adSetID, campaign.PlatformCampaignID, target.accountID, domain.ErrMetaAdNotInAdSet)
	}
	switch state.Status {
	case meta.StatusActive, meta.StatusPaused:
		return nil
	case meta.StatusDeleted, meta.StatusArchived:
		return fmt.Errorf("%s: ad %s is %s: %w", op, adID, state.Status, domain.ErrMetaAdUnwritable)
	}
	return fmt.Errorf("%s: ad %s reports a status this service does not recognise (%d bytes); nothing was changed", op, adID, len(state.Status))
}

// checkMetaAdAddGoal refuses (ErrMetaAdAddInvalid) an ad the campaign's optimization goal cannot run
// (#1159). The goal and the kind of the existing ads come from the create's result: update-campaign can
// replace the snapshot, but not what the ad set was created with. A result that records no goal (the
// objective's own, or an ad set reused by name) refuses nothing here, and Meta decides.
//
// With several ad sets only the ads of adSetID count.
func checkMetaAdAddGoal(campaign *model.Campaign, adSetID string, variant meta.AdVariant) error {
	var result meta.CampaignResult
	if err := json.Unmarshal(campaign.Result, &result); err != nil {
		return metaAdAddUnfit("the campaign's recorded result cannot be read; add the ad in Meta Ads Manager", err)
	}
	ads := []meta.AdVariant{variant}
	for _, ad := range result.Ads {
		if ad.AdSetID != "" && ad.AdSetID != adSetID {
			continue
		}
		ads = append(ads, meta.AdVariant{VideoAssetID: ad.VideoID})
	}
	if meta.CheckGoalCreatives(result.OptimizationGoal, result.Format, ads) == nil {
		return nil
	}
	// This endpoint's own words: the create's name metaConfig fields.
	if result.OptimizationGoal == meta.OptimizationThruPlay {
		return metaAdAddInvalid(domain.PreflightRefusalf("this campaign optimizes for video plays (ThruPlay), so its ads must be videos; set video_asset_id"))
	}
	return metaAdAddInvalid(domain.PreflightRefusalf("this campaign optimizes for ad recall, where Meta takes only images or only videos; make the new ad the kind its other ads are"))
}

// metaAdAddSnapshot reads the row's config snapshot (the metaConfig the create stored) for the
// settings the create put on every creative, and refuses (ErrMetaAdAddUnfit) one that cannot be used:
// a boost (#1136), a dynamic creative (#1154), unreadable, without variants, a carousel, an unknown objective, a lead form, a phone
// number, a message app, a custom conversion, a partner or a website leads setup other than the one the create's result records, or a creative setting whose deployment flag is
// off now.
//
// update-campaign can replace the snapshot, so what the row's result also records (the format, the
// lead form, the custom conversion and the conversion event) is compared here, and the objective with
// Meta's (checkMetaAdAddObjective). The optimization goal is not read from it at all (checkMetaAdAddGoal).
func metaAdAddSnapshot(campaign *model.Campaign) (metaConfig, error) {
	var snap metaConfig
	if metaIsBoost(campaign) {
		return snap, metaAdAddUnfit("this campaign promotes an existing post, whose one ad takes no copy of its own; add the ad in Meta Ads Manager", nil)
	}
	if metaIsDynamicCreative(campaign) {
		return snap, metaAdAddUnfit("this is a dynamic creative campaign, and Meta allows one ad in its ad set; an ad there can be neither added nor replaced, so create a new campaign instead", nil)
	}
	if len(campaign.ConfigSnapshot) == 0 || json.Unmarshal(campaign.ConfigSnapshot, &snap) != nil || len(snap.Variants) == 0 {
		return snap, metaAdAddUnfit("the campaign's recorded configuration cannot be read, so its ads' settings cannot be established; add the ad in Meta Ads Manager", nil)
	}
	var result meta.CampaignResult
	if err := json.Unmarshal(campaign.Result, &result); err != nil {
		return snap, metaAdAddUnfit("the campaign's recorded result cannot be read; add the ad in Meta Ads Manager", err)
	}
	for _, f := range []string{snap.Format, result.Format} {
		if format, err := meta.NormalizeFormat(f); err != nil || format == meta.FormatCarousel {
			return snap, metaAdAddUnfit("this is a carousel campaign, whose one ad holds every card; add the ad in Meta Ads Manager", err)
		}
	}
	if _, ok := meta.CampaignObjectiveOf(snap.Objective, snap.LeadFormID, snap.CallPhoneNumber, snap.ConversionEvent, snap.CustomConversionID); !ok {
		return snap, metaAdAddUnfit("the campaign's recorded objective is not one this service creates; add the ad in Meta Ads Manager", nil)
	}
	if recorded := strings.TrimSpace(result.LeadFormID); recorded != "" && recorded != strings.TrimSpace(snap.LeadFormID) {
		return snap, metaAdAddUnfit("the campaign's recorded configuration does not name the lead form its ads were created with; add the ad in Meta Ads Manager", nil)
	}
	if strings.TrimSpace(result.CallPhoneNumber) != strings.TrimSpace(snap.CallPhoneNumber) {
		return snap, metaAdAddUnfit("the campaign's recorded configuration and its create's result do not name the same phone number; add the ad in Meta Ads Manager", nil)
	}
	if !strings.EqualFold(strings.TrimSpace(result.MessageApp), strings.TrimSpace(snap.MessageApp)) {
		return snap, metaAdAddUnfit("the campaign's recorded configuration and its create's result do not name the same message app; add the ad in Meta Ads Manager", nil)
	}
	if strings.TrimSpace(result.CustomConversionID) != strings.TrimSpace(snap.CustomConversionID) {
		return snap, metaAdAddUnfit("the campaign's recorded configuration and its create's result do not name the same custom conversion; add the ad in Meta Ads Manager", nil)
	}
	// The create checks global_marketing_ops for a partner; replacing the snapshot does not (#1224).
	if strings.TrimSpace(snap.PartnerPageID) != result.PartnerPageID || strings.TrimSpace(snap.PartnerInstagramUserID) != result.PartnerInstagramUserID {
		return snap, metaAdAddUnfit("the campaign's recorded configuration and its create's result do not name the same partner; add the ad in Meta Ads Manager", nil)
	}
	// Meta reports OUTCOME_LEADS for a website leads campaign and for a lead form one, so the event or
	// custom conversion the create recorded tells them apart (#1134, #1139).
	website, form := meta.IsWebsiteLeads(snap.Objective, snap.ConversionEvent, snap.CustomConversionID), strings.TrimSpace(snap.LeadFormID) != ""
	converts := strings.TrimSpace(result.ConversionEvent+result.CustomConversionID) != ""
	if (website && !converts) || (form && converts) {
		return snap, metaAdAddUnfit("the campaign's recorded configuration and its create's result disagree on whether it collects leads on the website or in a lead form; add the ad in Meta Ads Manager", nil)
	}
	for _, g := range []struct {
		used      bool
		what, env string
	}{
		{strings.TrimSpace(snap.CallToAction) != "", "a chosen button", constants.EnvMetaCallToActionEnabled},
		{strings.TrimSpace(snap.LeadFormID) != "", "a lead form", constants.EnvMetaLeadFormsEnabled},
		{strings.TrimSpace(snap.CallPhoneNumber) != "", "a phone number", constants.EnvMetaCallAdsEnabled},
		{strings.TrimSpace(snap.MessageApp) != "", "a message app", constants.EnvMetaMessageAdsEnabled},
		{snap.AdvantageCreative, "Advantage+ creative", constants.EnvMetaAdvantageCreativeEnabled},
		{strings.TrimSpace(snap.PartnerPageID+snap.PartnerInstagramUserID) != "", "a partner", constants.EnvMetaPartnershipAdsEnabled},
	} {
		if g.used && os.Getenv(g.env) != "true" {
			return snap, metaAdAddUnfit(fmt.Sprintf("this campaign's ads use %s, which needs %s, and that is off on this deployment; add the ad in Meta Ads Manager, or ask an operator to enable it", g.what, g.env), nil)
		}
	}
	return snap, nil
}

// checkMetaAdAddObjective refuses a campaign Meta reports with another objective than the snapshot's,
// whose creative settings would then not be this campaign's.
func checkMetaAdAddObjective(settings *meta.CampaignSettings, snap metaConfig) error {
	want, _ := meta.CampaignObjectiveOf(snap.Objective, snap.LeadFormID, snap.CallPhoneNumber, snap.ConversionEvent, snap.CustomConversionID)
	if settings.Objective == nil || *settings.Objective == "" {
		return metaAdAddUnfit("Meta did not report the campaign's objective, so a new ad cannot be matched to it", nil)
	}
	if *settings.Objective != want {
		return metaAdAddUnfit("Meta reports another objective for this campaign than its record; add the ad in Meta Ads Manager",
			fmt.Errorf("campaign %s: objective is not %s (%d bytes)", settings.CampaignID, want, len(*settings.Objective)))
	}
	return nil
}

// metaAdAddUnfit is a 409: the campaign's state refuses the ad. reason is a service-authored sentence.
func metaAdAddUnfit(reason string, cause error) error {
	err := errors.Join(domain.ErrMetaAdAddUnfit, domain.PreflightRefusalf("%s", reason))
	if cause != nil {
		// The refusal stays first, so errors.As finds reason and never the cause's own.
		err = errors.Join(err, cause)
	}
	return fmt.Errorf("%s: %w", opAddMetaAd, err)
}

// metaAdAddInvalid is a 400 carrying err's refusal in this endpoint's wording.
func metaAdAddInvalid(err error) error {
	return fmt.Errorf("%s: %w", opAddMetaAd, errors.Join(domain.ErrMetaAdAddInvalid, domain.PreflightRefusalf("%s", metaAdAddText(err))))
}

// metaAdAddErr maps an error of the platform's ad add. One that matches none of its refusals or write
// errors is returned as it is: a failed read, with nothing written.
func metaAdAddErr(err error) error {
	var ae *meta.AdAddError
	switch {
	case errors.As(err, &ae):
		return model.NewMetaAdAddWriteError(model.MetaAdAddWriteError{
			Stage: model.MetaAdAddStage(ae.Stage), Unconfirmed: ae.Unconfirmed,
			VideoID: ae.VideoID, ImageUploaded: ae.ImageUploaded, CreativeID: ae.CreativeID,
		}, err)
	case errors.Is(err, meta.ErrAdAddNoTime):
		return fmt.Errorf("%s: %w", opAddMetaAd, errors.Join(domain.ErrMetaAdAddNoTime, err))
	case errors.Is(err, meta.ErrAdAddInvalid):
		return metaAdAddInvalid(err)
	case errors.Is(err, meta.ErrAdAddUnfit):
		return metaAdAddUnfit("the campaign's recorded settings cannot be used for a new ad: "+metaAdAddText(err), nil)
	}
	return fmt.Errorf("%s: %w", opAddMetaAd, err)
}

// metaAdAddWording turns the create's refusal sentences into this endpoint's: the request members'
// names, and one ad for a numbered variant.
var (
	metaAdAddVariantRE = regexp.MustCompile(`(meta )?variant \d+:?`)
	metaAdAddWording   = strings.NewReplacer(
		domain.ErrCreateConfigInvalid.Error()+": ", "", "meta lead form: ", "", "; nothing was created", "",
		"metaConfig.variants[].imageAssetId on a video variant", "image_asset_id with video_asset_id",
		"variants[].imageAssetId on a video variant", "image_asset_id with video_asset_id",
		"metaConfig.variants[].videoAssetId with leadFormId", "video_asset_id on a lead form campaign",
		"variants[].videoAssetId with leadFormId", "video_asset_id on a lead form campaign",
		"metaConfig.variants[].videoAssetId", "video_asset_id", "variants[].videoAssetId", "video_asset_id",
		"metaConfig.variants[0].videoAssetId", "video_asset_id", "metaConfig.variants[0].imageAssetId", "image_asset_id",
		"a video variant", "a video ad", "imageAssetId", "image_asset_id", "videoAssetId", "video_asset_id",
		"meta variants reference", "the new ad references", "; split the campaign or reuse fewer assets", "",
	)
)

// metaAdAddText is err's operator-safe refusal text in this endpoint's words.
func metaAdAddText(err error) string {
	var refusal *domain.PreflightRefusal
	if !errors.As(err, &refusal) {
		return "the new ad is not valid"
	}
	return metaAdAddVariantRE.ReplaceAllString(metaAdAddWording.Replace(refusal.OperatorMessage()), "the new ad")
}
