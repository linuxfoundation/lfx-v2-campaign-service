// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/google/uuid"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/hubspot"
)

// SetCreativeAssetRepo binds the stored-asset read path behind hubspotConfig.heroAssetId. Same
// contract as MetaDispatcher.SetCreativeAssetRepo: called once by registerDispatchers before
// the dispatcher is shared, and a nil argument is ignored rather than stored as a typed nil.
func (d *HubSpotDispatcher) SetCreativeAssetRepo(r creativeAssetReader) {
	if r == nil {
		return
	}
	d.creatives = r
}

// SetAssetReserver binds the PROCESS-WIDE creative-asset memory budget, the same instance
// every other dispatcher that holds asset bytes charges.
func (d *HubSpotDispatcher) SetAssetReserver(a *AssetReserver) { d.assets = a }

// CreativeAssetRepoIsSet reports whether the creative-asset read path was bound. Exported for
// the container wiring test, for the reason MetaDispatcher.CreativeAssetRepoIsSet gives.
func (d *HubSpotDispatcher) CreativeAssetRepoIsSet() bool { return d.creatives != nil }

// AssetReserverIsSet reports whether the aggregate asset budget was bound.
func (d *HubSpotDispatcher) AssetReserverIsSet() bool { return d.assets != nil }

// SharesAssetReserver is MetaDispatcher.SharesAssetReserver for the HubSpot dispatcher.
func (d *HubSpotDispatcher) SharesAssetReserver(a *AssetReserver) bool {
	return a != nil && d.assets == a
}

// heroAssetFailureWarning tells the operator the one way a stored header image can still be
// missing from a NEWSLETTER draft after the asset itself was accepted: HubSpot's file manager
// refused or did not confirm the upload, and the draft keeps the previous issue's header.
const heroAssetFailureWarning = "The header image could not be uploaded to HubSpot, so the draft keeps the previous issue's header. Replace it in the HubSpot editor, or stage again once HubSpot's file manager answers."

// heroAssetNoHeroWarning is heroAssetFailureWarning for every other email: the full rebuild has
// no previous header to keep, so the draft is staged without a hero.
const heroAssetNoHeroWarning = "The hero image could not be uploaded to HubSpot, so the draft is staged without a hero. Add it in the HubSpot editor, or stage again once HubSpot's file manager answers."

// resolveHeroAsset loads the stored image hubspotConfig.heroAssetId names, returning nil when
// none is requested. On success cfg.HeroAssetID is replaced with the canonical uuid (so the
// snapshot never stores a caller spelling) and the returned release func owns the memory
// reservation, which the caller holds until the upload is done. On ANY failure the reservation
// is released here and the returned func is a no-op, exactly as resolveMicrosoftImage does.
func (d *HubSpotDispatcher) resolveHeroAsset(ctx context.Context, brief *model.CampaignBrief, cfg *hubspotConfig) (*model.CreativeAsset, func(), error) {
	asset, release, err := d.resolveImageAsset(ctx, brief, "hubspotConfig.heroAssetId", cfg.HeroAssetID)
	if err != nil || asset == nil {
		return nil, release, err
	}
	cfg.HeroAssetID = asset.ID
	return asset, release, nil
}

// resolveImageAsset loads the stored image a config field names, returning nil when the field
// is blank. The returned release func owns the memory reservation, which the caller holds until
// the upload is done; on ANY failure the reservation is released here and the func is a no-op.
//
// Every refusal is pre-create: the asset is looked up SCOPED to the brief (project, brief,
// asset), so an asset of another brief or project is "does not exist for this brief", never
// another tenant's image; a non-image, an oversized file, an invalid id and an unconfigured
// store are each refused with a reason the operator can act on. field names the config field
// in those reasons.
func (d *HubSpotDispatcher) resolveImageAsset(ctx context.Context, brief *model.CampaignBrief, field, raw string) (*model.CreativeAsset, func(), error) {
	noop := func() {}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, noop, nil
	}
	parsed, err := uuid.Parse(raw)
	if err != nil {
		return nil, noop, domain.PreflightRefusalf("%s %s is not a valid asset id", field, domain.CallerValue(raw))
	}
	assetID := parsed.String()
	if d.creatives == nil {
		return nil, noop, domain.PreflightRefusalf("%s references creative asset %s but the creative-asset store is not configured", field, assetID)
	}

	release := noop
	succeeded := false
	defer func() {
		if !succeeded {
			release()
		}
	}()

	// PRICE BEFORE LOADING: the size read is one BIGINT, and HubSpot's own bound is below the
	// 30 MiB a stored asset may be, so an oversized asset is refused on its byte_size and never
	// materialised.
	size, err := d.creatives.GetAssetSize(ctx, brief.ProjectID, brief.ID, assetID)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return nil, noop, domain.PreflightRefusalf("%s references creative asset %s, which does not exist for this brief", field, assetID)
		}
		return nil, noop, fmt.Errorf("size creative asset %s: %w", assetID, err)
	}
	if size > hubspot.MaxImageUploadBytes {
		return nil, noop, domain.PreflightRefusalf("creative asset %s is %d bytes; HubSpot's file manager accepts at most %d bytes for an email image", assetID, size, hubspot.MaxImageUploadBytes)
	}
	rel, ok := d.assets.reserve(ctx, size)
	if !ok {
		return nil, noop, domain.PreflightRefusalf("creative asset %s (%d bytes) exceeds the memory concurrently available for dispatch; retry when other dispatches finish", assetID, size)
	}
	release = rel

	asset, err := d.creatives.GetAsset(ctx, brief.ProjectID, brief.ID, assetID)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return nil, noop, domain.PreflightRefusalf("%s references creative asset %s, which does not exist for this brief", field, assetID)
		}
		return nil, noop, fmt.Errorf("load creative asset %s: %w", assetID, err)
	}
	if asset == nil || len(asset.Bytes) == 0 {
		return nil, noop, domain.PreflightRefusalf("creative asset %s has no stored image bytes", assetID)
	}
	if !model.IsImageMimeType(asset.MimeType) {
		return nil, noop, domain.PreflightRefusalf("creative asset %s is %s, not an image; %s accepts PNG or JPEG", assetID, model.AssetKindPhrase(asset.MimeType), field)
	}
	asset.ID = assetID
	succeeded = true
	return asset, release, nil
}

// hostHeroImage is the hosted URL of the email's hero or header image: the stored asset when
// one was resolved, else the URL re-hosted by uploadHeroImage, else "". Best-effort on the
// upload itself, as uploadHeroImage is: by now the asset was accepted pre-create, so a failed
// upload leaves the draft without the image and says so, never fails the dispatch. newsletter
// picks what the operator is told: a newsletter keeps its previous issue's header, every other
// email is rebuilt without a hero.
func hostHeroImage(ctx context.Context, client *hubspot.Client, imageURL string, asset *model.CreativeAsset, newsletter bool) (hosted, warning string) {
	if asset == nil {
		return uploadHeroImage(ctx, client, strings.TrimSpace(imageURL))
	}
	stem := "header-image"
	if len(asset.Checksum) >= 12 {
		stem += "-" + asset.Checksum[:12]
	}
	hosted, err := client.UploadImageBytes(ctx, asset.Bytes, stem)
	if err != nil {
		if newsletter {
			slog.WarnContext(ctx, "could not upload the stored header image to hubspot; the draft keeps the previous issue's header",
				"asset_id", asset.ID, "bytes", len(asset.Bytes), "error", err)
			return "", heroAssetFailureWarning
		}
		slog.WarnContext(ctx, "could not upload the stored hero image to hubspot; the rebuilt email will have no hero section",
			"asset_id", asset.ID, "bytes", len(asset.Bytes), "error", err)
		return "", heroAssetNoHeroWarning
	}
	return hosted, ""
}
