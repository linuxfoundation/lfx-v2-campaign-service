// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// checkMetaDynamicCreative refuses a metaConfig.dynamicCreative (#1154) while
// META_DYNAMIC_CREATIVE_ENABLED is not exactly "true" (read per call), and otherwise one
// meta.NormalizeDynamicCreative refuses beside cfg's other fields. Nil is none. PreflightCreate passes
// the one decodeMetaDynamicCreative read.
func checkMetaDynamicCreative(cfg metaConfig, d *meta.DynamicCreative) error {
	if d == nil {
		return nil
	}
	if os.Getenv(constants.EnvMetaDynamicCreativeEnabled) != "true" {
		return metaCreativeOptionDisabled("dynamicCreative", constants.EnvMetaDynamicCreativeEnabled)
	}
	in := meta.CampaignInput{
		DynamicCreative: d, Variants: cfg.Variants, Format: cfg.Format, BoostPost: cfg.BoostPost,
		BoostInstagramMedia: cfg.BoostInstagramMedia,
		Objective:           cfg.Objective, OptimizationGoal: cfg.OptimizationGoal, LeadFormID: cfg.LeadFormID,
		ConversionEvent: cfg.ConversionEvent, CustomConversionID: cfg.CustomConversionID,
	}
	if cfg.AdvantageCreative {
		in.CreativeEnrollment = meta.EnrollOptIn
	}
	_, err := meta.NormalizeDynamicCreative(in)
	return err
}

// decodeMetaDynamicCreative decodes metaConfig.dynamicCreative on its own, for the same reason as
// decodeMetaTargeting. Beside one, a variants of the wrong type is refused too: it would decode to none
// and skip the refusal of the pair.
func decodeMetaDynamicCreative(config json.RawMessage) (*meta.DynamicCreative, error) {
	d, err := decodeMetaConfigObject[meta.DynamicCreative](config, "dynamicCreative",
		"images (a list of objects of imageAssetId or imageUrl, strings), primaryTexts, headlines and descriptions (string lists)")
	if err != nil || d == nil {
		return d, err
	}
	fields, keys := metaConfigFields(config)
	for _, k := range keys {
		var list []json.RawMessage
		if strings.EqualFold(k, "variants") && json.Unmarshal(fields[k], &list) != nil {
			return nil, domain.WrapPreflightRefusal(fmt.Errorf("%w: metaConfig: %s must be a list; omit it beside dynamicCreative", domain.ErrCreateConfigInvalid, quoteKey(k)))
		}
	}
	return d, nil
}

// metaSnapshotDynamicCreative is a copy of d for the config snapshot: asset ids as sent, URLs and texts
// redacted as a variant's are.
func metaSnapshotDynamicCreative(d *meta.DynamicCreative) *meta.DynamicCreative {
	if d == nil {
		return nil
	}
	out := &meta.DynamicCreative{
		Images:       make([]meta.DynamicImage, len(d.Images)),
		PrimaryTexts: sanitizeSnapshotTexts(d.PrimaryTexts),
		Headlines:    sanitizeSnapshotTexts(d.Headlines),
		Descriptions: sanitizeSnapshotTexts(d.Descriptions),
	}
	for i, img := range d.Images {
		out.Images[i] = meta.DynamicImage{ImageURL: sanitizeSnapshotURL(img.ImageURL), ImageAssetID: img.ImageAssetID}
	}
	return out
}

// metaIsDynamicCreative reports whether campaign was created with a dynamic creative, by its create
// result (a boolean) or its config snapshot (an object), which update-campaign can replace.
func metaIsDynamicCreative(campaign *model.Campaign) bool {
	for _, raw := range [][]byte{campaign.Result, campaign.ConfigSnapshot} {
		var rec struct{ DynamicCreative json.RawMessage }
		if json.Unmarshal(raw, &rec) != nil {
			continue
		}
		if v := string(rec.DynamicCreative); v != "" && v != "null" && v != "false" {
			return true
		}
	}
	return false
}
