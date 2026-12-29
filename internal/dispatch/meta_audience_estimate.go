// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
)

var _ service.MetaAudienceEstimator = (*MetaDispatcher)(nil)

// EstimateMetaAudience implements service.MetaAudienceEstimator (#1128). config is a create's
// envelope ({"metaConfig": …}), so it is decoded, gated and checked by the create's own functions and
// refused with the create's sentences. Credentials, the ad account and the Page resolve as for a
// create. called is false when nothing was sent to Meta.
func (d *MetaDispatcher) EstimateMetaAudience(ctx context.Context, projectID string, platform model.Provider, config json.RawMessage) (_ *model.MetaAudienceEstimate, called bool, _ error) {
	in, err := metaEstimateInput(config)
	if err != nil {
		return nil, false, err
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
	q, err := meta.PrepareAudienceEstimate(in, pageID)
	if err != nil {
		return nil, false, err
	}
	// Not cachedMetaClient, whose client carries no Page; built as Dispatch builds it.
	client := meta.NewClient(meta.Credentials{AccessToken: creds.AccessToken},
		meta.AccountConfig{AccountID: accountID, PageID: pageID, Label: res.label}, d.opts...)
	est, err := client.EstimateAudience(ctx, q)
	if err != nil {
		return nil, true, err
	}
	out := &model.MetaAudienceEstimate{AccountID: accountID, Status: string(est.Status), Countries: est.Countries}
	if est.Status == meta.AudienceEstimateAvailable {
		out.Lower, out.Upper = &est.Lower, &est.Upper
	}
	return out, true, nil
}

// metaEstimateInput decodes config and applies PreflightCreate's checks for every field that decides
// the audience; callToAction does not and is not judged. A wrong-typed field anywhere is refused, since the create's own strict decode fails on
// it.
func metaEstimateInput(config json.RawMessage) (meta.CampaignInput, error) {
	var none meta.CampaignInput
	if raw, err := metaAdSetsField(config); err != nil {
		return none, err
	} else if raw != nil {
		return none, metaAdSetsInvalid("an estimate is for one ad set; send one entry's geoTargets and targeting as metaConfig.geoTargets and metaConfig.targeting")
	}
	if err := checkMetaStringFieldShape(config); err != nil {
		return none, err
	}
	if err := checkMetaBoolFieldShape(config); err != nil {
		return none, err
	}
	t, err := decodeMetaTargeting(config)
	if err != nil {
		return none, err
	}
	if _, err := decodeMetaPlacements(config); err != nil {
		return none, err
	}
	bs, err := decodeMetaBrandSafety(config)
	if err != nil {
		return none, err
	}
	var cfg metaConfig
	if err := unmarshalPlatformConfig(config, "metaConfig", &cfg); err != nil {
		field := "a field"
		var te *json.UnmarshalTypeError
		if errors.As(err, &te) && te.Field != "" {
			field = te.Field // a key of metaConfig's own struct, never the caller's text
		}
		return none, domain.WrapPreflightRefusal(fmt.Errorf("%w: metaConfig: %s has the wrong type", domain.ErrCreateConfigInvalid, field))
	}
	cfg.CallToAction = "" // checked there too, but the button does not decide the audience
	if err := checkMetaCreativeOptions(cfg); err != nil {
		return none, err
	}
	// Not part of the audience, but the service's role check counts it, so it is judged too (#1224).
	if err := checkMetaPartner(cfg); err != nil {
		return none, err
	}
	if err := checkMetaAdvantagePlacements(cfg); err != nil {
		return none, err
	}
	if err := checkMetaPlacements(cfg); err != nil {
		return none, err
	}
	if err := checkMetaTargeting(t, cfg.Placements, cfg.Objective); err != nil {
		return none, err
	}
	if err := checkMetaBrandSafety(bs); err != nil {
		return none, err
	}
	if err := checkMetaSpecialAdCategories(cfg.SpecialAdCategories, cfg.SpecialAdCategoryCountries, t); err != nil {
		return none, err
	}
	if _, err := checkMetaMessageAd(cfg); err != nil {
		return none, err
	}
	if err := checkMetaCallAd(cfg, t, cfg.AdSets, false); err != nil {
		return none, err
	}
	return meta.CampaignInput{
		Objective: cfg.Objective, OptimizationGoal: cfg.OptimizationGoal,
		PixelID: cfg.PixelID, ConversionEvent: cfg.ConversionEvent, CustomConversionID: cfg.CustomConversionID, LeadFormID: cfg.LeadFormID,
		CallPhoneNumber: cfg.CallPhoneNumber, MessageApp: cfg.MessageApp,
		GeoTargets: cfg.GeoTargets, Placements: metaPlacements(cfg), Targeting: t, BrandSafety: bs,
		SpecialAdCategories: cfg.SpecialAdCategories, SpecialAdCategoryCountries: cfg.SpecialAdCategoryCountries,
	}, nil
}
