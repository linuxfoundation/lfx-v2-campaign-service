// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/google/uuid"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/hubspot"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/redact"
)

// maxBodyImages bounds hubspotConfig.bodyImages. A newsletter issue in the LF portal carries a
// handful of images; ten is above every issue read there and keeps the per-dispatch uploads,
// and the stored bytes held for them, bounded.
const maxBodyImages = 10

// resolveBodyImageAssets loads the stored images hubspotConfig.bodyImages name, by slot: entry
// i of the result is the asset entry i names, nil where the entry names none. Pre-create, under
// resolveImageAsset's rules, so a wrong id refuses the dispatch with nothing cloned. Each
// entry's AssetID is replaced with the canonical uuid. The returned release func releases every
// reservation taken; on failure they are released here and it is a no-op.
//
// One asset is resolved, held and charged against the shared memory budget ONCE, however many
// slots name it and whichever of uuid.Parse's spellings each uses, as meta.go's variants are:
// ten slots naming one 3 MB photo hold 3 MB, not 30, and a config cannot be refused for
// "exceeding" the budget with one image. hero is the stored hero asset already resolved for
// this dispatch, or nil; a slot naming it shares that resolution too.
func (d *HubSpotDispatcher) resolveBodyImageAssets(ctx context.Context, brief *model.CampaignBrief, cfg *hubspotConfig, hero *model.CreativeAsset) ([]*model.CreativeAsset, func(), error) {
	noop := func() {}
	if len(cfg.BodyImages) == 0 {
		return nil, noop, nil
	}
	if len(cfg.BodyImages) > maxBodyImages {
		return nil, noop, domain.PreflightRefusalf("hubspotConfig.bodyImages names %d images; at most %d are accepted", len(cfg.BodyImages), maxBodyImages)
	}
	assets := make([]*model.CreativeAsset, len(cfg.BodyImages))
	releases := make([]func(), 0, len(cfg.BodyImages))
	releaseAll := func() {
		for _, r := range releases {
			r()
		}
	}
	byID := map[string]*model.CreativeAsset{}
	if hero != nil {
		byID[hero.ID] = hero
	}
	for i := range cfg.BodyImages {
		// Canonical before it is a cache key: an unparseable id falls through to
		// resolveImageAsset, which refuses it with the field's name.
		if parsed, perr := uuid.Parse(strings.TrimSpace(cfg.BodyImages[i].AssetID)); perr == nil {
			if known, seen := byID[parsed.String()]; seen {
				assets[i] = known
				cfg.BodyImages[i].AssetID = known.ID
				continue
			}
		}
		field := fmt.Sprintf("hubspotConfig.bodyImages[%d].assetId", i)
		asset, release, err := d.resolveImageAsset(ctx, brief, field, cfg.BodyImages[i].AssetID)
		if err != nil {
			releaseAll()
			return nil, noop, err
		}
		if asset == nil {
			continue
		}
		releases = append(releases, release)
		assets[i] = asset
		byID[asset.ID] = asset
		cfg.BodyImages[i].AssetID = asset.ID
	}
	return assets, releaseAll, nil
}

// hostBodyImages hosts a newsletter issue's own slot images in HubSpot's file manager, by
// slot: entry i of the result is slot i+1's image with its alt text and link, or an image with
// no Src when the entry named none or its upload failed. assets are the stored assets
// resolveBodyImageAssets loaded, by the same index; an asset wins over the entry's URL.
//
// Best-effort, as uploadHeroImage is: a slot whose image could not be hosted keeps the previous
// issue's image, and the operator is told which one and why.
//
// One stored asset is uploaded ONCE: slots naming the same asset share its hosted copy, and so
// does a slot naming the hero's asset (hostedByAsset, seeded by the caller with the hero's
// hosted URL). Ten slots of one photo are one file in the portal, not ten.
func hostBodyImages(ctx context.Context, client *hubspot.Client, images []hubspotBodyImage, assets []*model.CreativeAsset, hostedByAsset map[string]string) ([]hubspot.HeaderImage, []string) {
	if len(images) == 0 {
		return nil, nil
	}
	if hostedByAsset == nil {
		hostedByAsset = map[string]string{}
	}
	out := make([]hubspot.HeaderImage, len(images))
	var warnings []string
	for i, entry := range images {
		out[i] = hubspot.HeaderImage{Alt: strings.TrimSpace(entry.Alt), Link: strings.TrimSpace(entry.Link)}
		var asset *model.CreativeAsset
		if i < len(assets) {
			asset = assets[i]
		}
		imageURL := strings.TrimSpace(entry.ImageURL)
		switch {
		case asset != nil && hostedByAsset[asset.ID] != "":
			out[i].Src = hostedByAsset[asset.ID]
		case asset != nil:
			stem := fmt.Sprintf("newsletter-image-%d", i+1)
			if len(asset.Checksum) >= 12 {
				stem += "-" + asset.Checksum[:12]
			}
			hosted, err := client.UploadImageBytes(ctx, asset.Bytes, stem)
			if err != nil {
				slog.WarnContext(ctx, "could not upload a stored newsletter image to hubspot; the slot keeps the previous issue's image",
					"slot", i+1, "asset_id", asset.ID, "bytes", len(asset.Bytes), "error", err)
				warnings = append(warnings, bodyImageFailureWarning(i+1, "HubSpot's file manager refused or did not confirm the upload."))
				continue
			}
			out[i].Src = hosted
			hostedByAsset[asset.ID] = hosted
		case imageURL != "":
			hosted, err := client.UploadImage(ctx, imageURL)
			if err != nil {
				slog.WarnContext(ctx, "could not re-host a newsletter image in hubspot; the slot keeps the previous issue's image",
					"slot", i+1, "source_url", redact.URLUserinfo(imageURL), "error", err)
				warnings = append(warnings, bodyImageFailureWarning(i+1, heroFailureReason(err)))
				continue
			}
			out[i].Src = hosted
		}
	}
	return out, warnings
}

// bodyImageFailureWarning tells the operator which slot's image did not make it into the draft
// and why, in heroFailureReason's fixed vocabulary.
func bodyImageFailureWarning(slot int, reason string) string {
	return fmt.Sprintf("Image %d could not be added to the draft: %s The slot keeps the previous issue's image, if it had one. Replace it in the HubSpot editor.", slot, reason)
}

// keptBodyImagesWarning tells the operator that the draft still carries the previous issue's
// images in some of its slots, so they are checked rather than sent as they are. variant names
// variant B's, which can differ from the issue's when B's body places other slots.
func keptBodyImagesWarning(n int, variant bool) string {
	where := "The draft keeps"
	if variant {
		where = "Variant B keeps"
	}
	if n == 1 {
		return where + " 1 image from the previous issue in its image slot. Replace it in the HubSpot editor if this issue needs its own, or add an image link to the notes beside the item."
	}
	return fmt.Sprintf("%s %d images from the previous issue in its image slots. Replace them in the HubSpot editor if this issue needs its own, or add image links to the notes beside the items.", where, n)
}
