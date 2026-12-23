// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/google/uuid"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/linkedin"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// LinkedIn creative images from stored assets (LFXV2-2665).
//
// A LinkedIn variant may name a stored creative asset (linkedInConfig.variants[].imageAssetId),
// which becomes that variant's dark-post thumbnail through LinkedIn's Images API (see
// internal/platform/linkedin/images.go); on a format "text" create (#586) a text ad may name one
// instead (linkedInConfig.textAds[].imageAssetId), checked against the Text Ad image rules, and
// every refusal names the field the asset came from. The safety properties are Meta's and
// Microsoft's:
//
//   - VALIDATE BEFORE MUTATING. Every named asset is resolved within the brief, sized, charged
//     against the shared AssetReserver, loaded and checked against LinkedIn's single image ad
//     limits before CreateCampaign runs. Every failure here is a pre-create error: the claim
//     is released and nothing exists upstream.
//   - UPLOAD AT MOST ONCE. Variants naming the same asset share one upload, and the client
//     uploads only after the campaign is ensured, so every exit after the first upload returns
//     a partial result, the claim is retained, and the orchestrator never re-dispatches it. The
//     minted URNs are recorded on the result (CampaignResult.ImageURNs).
//   - DEFINITE VS UNCONFIRMED. An image failure leaves the campaign created_degraded with zero
//     creatives and a Steps entry saying "NOT uploaded" or "UNCONFIRMED", built from the
//     client's status-only error text, never upstream message text.

// SetCreativeAssetRepo binds the creative-asset read path, mirroring
// MetaDispatcher.SetCreativeAssetRepo: called once by registerDispatchers before the dispatcher
// is shared, and a nil argument is ignored rather than stored as a typed nil.
func (d *LinkedInDispatcher) SetCreativeAssetRepo(r creativeAssetReader) {
	if r == nil {
		return
	}
	d.creatives = r
}

// SetAssetReserver binds the PROCESS-WIDE creative-asset memory budget, the same instance the
// Meta and Microsoft dispatchers hold, so the bound stays one bound across all three.
func (d *LinkedInDispatcher) SetAssetReserver(a *AssetReserver) {
	if a == nil {
		return
	}
	d.assets = a
}

// CreativeAssetRepoIsSet reports whether the creative-asset read path was bound. Exported for
// the container wiring test.
func (d *LinkedInDispatcher) CreativeAssetRepoIsSet() bool { return d.creatives != nil }

// AssetReserverIsSet reports whether the aggregate asset budget was bound.
func (d *LinkedInDispatcher) AssetReserverIsSet() bool { return d.assets != nil }

// SharesAssetReserver reports whether this dispatcher charges exactly a. Exported for the
// container test that proves LinkedIn is on the container's ONE budget rather than a second one.
func (d *LinkedInDispatcher) SharesAssetReserver(a *AssetReserver) bool {
	return a != nil && d.assets == a
}

// linkedinVideoEnabled reports whether this deployment opted in to LinkedIn video Sponsored
// Content (#586). Read per call so it flips without a rebuild. Off by default: the Videos API
// upload and the video dark post have not been exercised against a live LinkedIn account.
func linkedinVideoEnabled() bool {
	return os.Getenv(constants.EnvLinkedInAdsVideoEnabled) == "true"
}

// linkedinVideoThumbnailEnabled reports whether this deployment opted in to
// linkedInConfig.variants[].thumbnailAssetId (#1044). Read per call so it flips without a rebuild.
// Off by default: the Videos API thumbnail upload has not been exercised against a live LinkedIn
// account, and its upload URL is not in the docs' sample response.
func linkedinVideoThumbnailEnabled() bool {
	return os.Getenv(constants.EnvLinkedInAdsVideoThumbnailEnabled) == "true"
}

// checkLinkedInVideoVariants is the synchronous (400) check of the video request shape (#586),
// run by PreflightCreate before a job exists and again by Dispatch. With no variant naming a
// videoAssetId it returns nil, so a config without videos behaves exactly as before. Otherwise it
// refuses: the feature off; a videoAssetId that is not a uuid; a variant carrying a video and an
// image; and a mix of video and non-video variants, which a SINGLE_VIDEO campaign cannot hold.
// A thumbnailAssetId (#1044) is refused with its feature off, when it is not a uuid, on a variant
// without a video, or when variants sharing a video name different thumbnails. Whether the assets
// exist, and are an MP4 and an image LinkedIn accepts, is decided at dispatch.
func checkLinkedInVideoVariants(cfg linkedinConfig) error {
	videos := 0
	thumbOf := map[string]string{} // canonical video id -> canonical thumbnail id ("" for none)
	for i, v := range cfg.Variants {
		raw := strings.TrimSpace(v.VideoAssetID)
		rawThumb := strings.TrimSpace(v.ThumbnailAssetID)
		if rawThumb != "" {
			if !linkedinVideoThumbnailEnabled() {
				return domain.WrapPreflightRefusal(fmt.Errorf("%w: linkedInConfig.variants[].thumbnailAssetId is disabled on this deployment (%s is not \"true\"); omit it, or ask an operator to set %s to \"true\"",
					domain.ErrCreateConfigInvalid, constants.EnvLinkedInAdsVideoThumbnailEnabled, constants.EnvLinkedInAdsVideoThumbnailEnabled))
			}
			if raw == "" {
				return domain.WrapPreflightRefusal(fmt.Errorf("%w: linkedInConfig.variants[%d] supplies a thumbnailAssetId without a videoAssetId; a thumbnail is only for a video variant", domain.ErrCreateConfigInvalid, i))
			}
			if _, err := uuid.Parse(rawThumb); err != nil {
				return domain.WrapPreflightRefusal(fmt.Errorf("%w: linkedInConfig.variants[%d].thumbnailAssetId %s is not a valid asset id", domain.ErrCreateConfigInvalid, i, domain.CallerValue(rawThumb)))
			}
		}
		if raw == "" {
			continue
		}
		videos++
		if !linkedinVideoEnabled() {
			return domain.WrapPreflightRefusal(fmt.Errorf("%w: linkedInConfig.variants[].videoAssetId is disabled on this deployment (%s is not \"true\"); omit it, or ask an operator to set %s to \"true\"",
				domain.ErrCreateConfigInvalid, constants.EnvLinkedInAdsVideoEnabled, constants.EnvLinkedInAdsVideoEnabled))
		}
		if _, err := uuid.Parse(raw); err != nil {
			return domain.WrapPreflightRefusal(fmt.Errorf("%w: linkedInConfig.variants[%d].videoAssetId %s is not a valid asset id", domain.ErrCreateConfigInvalid, i, domain.CallerValue(raw)))
		}
		if strings.TrimSpace(v.ImageURN) != "" || strings.TrimSpace(v.ImageAssetID) != "" {
			return domain.WrapPreflightRefusal(fmt.Errorf("%w: linkedInConfig.variants[%d] supplies a videoAssetId together with an image; a video variant carries no image", domain.ErrCreateConfigInvalid, i))
		}
		if strings.TrimSpace(v.Description) != "" {
			return domain.WrapPreflightRefusal(fmt.Errorf("%w: linkedInConfig.variants[%d] supplies a videoAssetId together with a description; the description is the article's (#588) and a video post has none", domain.ErrCreateConfigInvalid, i))
		}
		// uuid.Parse accepted both above; the canonical spellings are compared.
		video, thumb := uuid.MustParse(raw).String(), ""
		if rawThumb != "" {
			thumb = uuid.MustParse(rawThumb).String()
		}
		if thumb == video {
			return domain.WrapPreflightRefusal(fmt.Errorf("%w: linkedInConfig.variants[%d] names creative asset %s as both its videoAssetId and its thumbnailAssetId; a thumbnail is a PNG or JPEG", domain.ErrCreateConfigInvalid, i, video))
		}
		if prev, ok := thumbOf[video]; ok && prev != thumb {
			return domain.WrapPreflightRefusal(fmt.Errorf("%w: linkedInConfig.variants[%d] names video %s with a different thumbnailAssetId from an earlier variant; a video has one thumbnail, so variants sharing it must name the same one or none", domain.ErrCreateConfigInvalid, i, video))
		}
		thumbOf[video] = thumb
	}
	if videos > 0 && videos != len(cfg.Variants) {
		return domain.WrapPreflightRefusal(fmt.Errorf("%w: linkedInConfig.variants mixes %d video variant(s) with %d without a videoAssetId; a LinkedIn video campaign (format SINGLE_VIDEO) takes only video creatives, so give every variant a videoAssetId or none", domain.ErrCreateConfigInvalid, videos, len(cfg.Variants)-videos))
	}
	return nil
}

// resolveLinkedInImages loads and validates every stored image, video (#586) AND video thumbnail
// (#1044) cfg's variants name, returning nil maps when none does. On success each variant's
// ImageAssetID/VideoAssetID/ThumbnailAssetID is replaced with the canonical uuid (so the snapshot never stores a caller spelling), and the
// returned release func owns ONE reservation for all distinct assets of both kinds, held until
// the dispatch returns. One reservation rather than one per kind, so a dispatch never holds part
// of the shared budget while waiting for the rest. On any failure, including a panic, the
// reservation is released here and the returned func is a no-op.
//
// Every asset is looked up SCOPED to the brief (project, brief, asset), so an asset of another
// brief or project is "does not exist for this brief", never another tenant's image or video.
func (d *LinkedInDispatcher) resolveLinkedInImages(ctx context.Context, brief *model.CampaignBrief, cfg *linkedinConfig) (map[string]linkedin.ImageUpload, map[string]linkedin.VideoUpload, map[string]linkedin.ImageUpload, func(), error) {
	noop := func() {}
	var order, videoOrder, thumbOrder []string
	seen := map[string]bool{}
	isVideo := map[string]bool{}
	isThumb := map[string]bool{}
	// A variant may name a video (#586) instead of an image; a video variant carries no image.
	for i := range cfg.Variants {
		v := &cfg.Variants[i]
		rawVideo := strings.TrimSpace(v.VideoAssetID)
		v.VideoAssetID = ""
		if rawVideo == "" {
			continue
		}
		parsed, err := uuid.Parse(rawVideo)
		if err != nil {
			return nil, nil, nil, noop, domain.PreflightRefusalf("linkedInConfig.variants[%d].videoAssetId %s is not a valid asset id", i, domain.CallerValue(rawVideo))
		}
		if strings.TrimSpace(v.ImageURN) != "" || strings.TrimSpace(v.ImageAssetID) != "" {
			return nil, nil, nil, noop, domain.PreflightRefusalf("linkedInConfig.variants[%d] supplies a videoAssetId together with an image; a video variant carries no image", i)
		}
		v.VideoAssetID = parsed.String()
		if !seen[v.VideoAssetID] {
			seen[v.VideoAssetID], isVideo[v.VideoAssetID] = true, true
			videoOrder = append(videoOrder, v.VideoAssetID)
		}
	}
	// A video variant may name its video's thumbnail (#1044), a stored image. Checked after every
	// video is known, so an asset named as both is refused whichever variant comes first.
	for i := range cfg.Variants {
		v := &cfg.Variants[i]
		rawThumb := strings.TrimSpace(v.ThumbnailAssetID)
		v.ThumbnailAssetID = ""
		if rawThumb == "" {
			continue
		}
		parsed, err := uuid.Parse(rawThumb)
		if err != nil {
			return nil, nil, nil, noop, domain.PreflightRefusalf("linkedInConfig.variants[%d].thumbnailAssetId %s is not a valid asset id", i, domain.CallerValue(rawThumb))
		}
		if v.VideoAssetID == "" {
			return nil, nil, nil, noop, domain.PreflightRefusalf("linkedInConfig.variants[%d] supplies a thumbnailAssetId without a videoAssetId; a thumbnail is only for a video variant", i)
		}
		v.ThumbnailAssetID = parsed.String()
		if isVideo[v.ThumbnailAssetID] {
			return nil, nil, nil, noop, domain.PreflightRefusalf("linkedInConfig.variants name creative asset %s as both a video and a thumbnail", v.ThumbnailAssetID)
		}
		if !seen[v.ThumbnailAssetID] {
			seen[v.ThumbnailAssetID], isThumb[v.ThumbnailAssetID] = true, true
			thumbOrder = append(thumbOrder, v.ThumbnailAssetID)
		}
	}
	// A text create (#586) carries its images on textAds, under the Text Ad image rules; the
	// format was already resolved, and a text create has no variants (linkedinFormat).
	type imageRef struct {
		field    string
		assetID  *string
		imageURN string
	}
	// Grown by append rather than pre-sized from len+len (CodeQL go/allocation-size-overflow).
	var refs []imageRef
	for i := range cfg.Variants {
		refs = append(refs, imageRef{fmt.Sprintf("variants[%d]", i), &cfg.Variants[i].ImageAssetID, cfg.Variants[i].ImageURN})
	}
	for i := range cfg.TextAds {
		refs = append(refs, imageRef{fmt.Sprintf("textAds[%d]", i), &cfg.TextAds[i].ImageAssetID, cfg.TextAds[i].ImageURN})
	}
	// A carousel create (#665) carries its images on carouselCards, under the carousel image
	// rules; like a text create it has no variants.
	for i := range cfg.CarouselCards {
		refs = append(refs, imageRef{fmt.Sprintf("carouselCards[%d]", i), &cfg.CarouselCards[i].ImageAssetID, ""})
	}
	for _, ref := range refs {
		raw := strings.TrimSpace(*ref.assetID)
		if raw == "" {
			*ref.assetID = ""
			continue
		}
		parsed, err := uuid.Parse(raw)
		if err != nil {
			return nil, nil, nil, noop, domain.PreflightRefusalf("linkedInConfig.%s.imageAssetId %s is not a valid asset id", ref.field, domain.CallerValue(raw))
		}
		if strings.TrimSpace(ref.imageURN) != "" {
			return nil, nil, nil, noop, domain.PreflightRefusalf("linkedInConfig.%s supplies both imageUrn and imageAssetId; supply one", ref.field)
		}
		*ref.assetID = parsed.String()
		if isVideo[*ref.assetID] {
			return nil, nil, nil, noop, domain.PreflightRefusalf("linkedInConfig.variants name creative asset %s as both an image and a video", *ref.assetID)
		}
		if isThumb[*ref.assetID] {
			return nil, nil, nil, noop, domain.PreflightRefusalf("linkedInConfig.variants name creative asset %s as both an image and a video thumbnail", *ref.assetID)
		}
		if !seen[*ref.assetID] {
			seen[*ref.assetID] = true
			order = append(order, *ref.assetID)
		}
	}
	maxBytes := linkedin.MaxImageBytesForFormat(cfg.Format)
	// The refusals below name the field the assets came from: a text create references them
	// from textAds[].imageAssetId and may not carry variants at all.
	adKind, field := "single image ads", "variants"
	switch cfg.Format {
	case linkedin.FormatText:
		adKind, field = "text ads", "textAds"
	case linkedin.FormatCarousel:
		adKind, field = "carousel ads", "carouselCards"
	}
	all := append(append(append([]string{}, order...), videoOrder...), thumbOrder...)
	if len(all) == 0 {
		return nil, nil, nil, noop, nil
	}
	if d.creatives == nil {
		return nil, nil, nil, noop, domain.PreflightRefusalf("linkedInConfig.%s reference creative asset %s but the creative-asset store is not configured", field, all[0])
	}

	// PRICE BEFORE LOADING: one BIGINT per asset, so an oversized asset is refused on its
	// byte_size and never materialised, and the reservation is taken before any blob is read.
	var total int64
	for _, assetID := range all {
		size, err := d.creatives.GetAssetSize(ctx, brief.ProjectID, brief.ID, assetID)
		if err != nil {
			if errors.Is(err, domain.ErrNotFound) {
				return nil, nil, nil, noop, domain.PreflightRefusalf("linkedInConfig.%s reference creative asset %s, which does not exist for this brief", field, assetID)
			}
			return nil, nil, nil, noop, fmt.Errorf("size creative asset %s: %w", assetID, err)
		}
		if isThumb[assetID] {
			if size > linkedin.MaxVideoThumbnailBytes {
				return nil, nil, nil, noop, domain.PreflightRefusalf("creative asset %s is %d bytes; LinkedIn video thumbnails accept at most %d bytes", assetID, size, linkedin.MaxVideoThumbnailBytes)
			}
		} else if isVideo[assetID] {
			if size < linkedin.MinVideoBytes || size > linkedin.MaxVideoBytes {
				return nil, nil, nil, noop, domain.PreflightRefusalf("creative asset %s is %d bytes; LinkedIn video ads accept %d to %d bytes", assetID, size, linkedin.MinVideoBytes, linkedin.MaxVideoBytes)
			}
		} else if size > maxBytes {
			return nil, nil, nil, noop, domain.PreflightRefusalf("creative asset %s is %d bytes; LinkedIn %s accept at most %d bytes", assetID, size, adKind, maxBytes)
		}
		total += size
	}
	if total > maxVariantAssetBytes {
		return nil, nil, nil, noop, domain.PreflightRefusalf("linkedInConfig.%s reference %d bytes of distinct creative assets; at most %d may be used in one dispatch", field, total, maxVariantAssetBytes)
	}

	release := noop
	succeeded := false
	defer func() {
		if !succeeded {
			release()
		}
	}()
	rel, ok := d.assets.reserve(ctx, total)
	if !ok {
		return nil, nil, nil, noop, domain.PreflightRefusalf("creative assets (%d bytes) exceed the memory concurrently available for dispatch; retry when other dispatches finish", total)
	}
	release = rel

	var images, thumbnails map[string]linkedin.ImageUpload
	var videos map[string]linkedin.VideoUpload
	for _, assetID := range all {
		asset, err := d.creatives.GetAsset(ctx, brief.ProjectID, brief.ID, assetID)
		if err != nil {
			if errors.Is(err, domain.ErrNotFound) {
				return nil, nil, nil, noop, domain.PreflightRefusalf("linkedInConfig.%s reference creative asset %s, which does not exist for this brief", field, assetID)
			}
			return nil, nil, nil, noop, fmt.Errorf("load creative asset %s: %w", assetID, err)
		}
		if asset == nil || len(asset.Bytes) == 0 {
			// Refused rather than skipped: the caller asked for an image or a video, and silently
			// creating an ad without it would spend on a creative nobody approved.
			return nil, nil, nil, noop, domain.PreflightRefusalf("creative asset %s has no stored bytes", assetID)
		}
		if isThumb[assetID] {
			if !model.IsImageMimeType(asset.MimeType) {
				return nil, nil, nil, noop, domain.PreflightRefusalf("linkedInConfig.variants name creative asset %s as thumbnailAssetId, but it is %s; a thumbnail is a PNG or JPEG", assetID, model.AssetKindPhrase(asset.MimeType))
			}
			img := linkedin.ImageUpload{Data: asset.Bytes, MimeType: asset.MimeType}
			if err := linkedin.ValidateVideoThumbnail(img); err != nil {
				return nil, nil, nil, noop, domain.WrapPreflightRefusal(fmt.Errorf("creative asset %s: %w", assetID, err))
			}
			if thumbnails == nil {
				thumbnails = map[string]linkedin.ImageUpload{}
			}
			thumbnails[assetID] = img
			continue
		}
		if isVideo[assetID] {
			if asset.MimeType != model.MimeTypeMP4 {
				if model.IsImageMimeType(asset.MimeType) {
					return nil, nil, nil, noop, domain.PreflightRefusalf("linkedInConfig.variants name creative asset %s as videoAssetId, but it is an image; name it as imageAssetId", assetID)
				}
				return nil, nil, nil, noop, domain.PreflightRefusalf("linkedInConfig.variants name creative asset %s as videoAssetId, but it is %s; a video is an MP4", assetID, model.AssetKindPhrase(asset.MimeType))
			}
			vid := linkedin.VideoUpload{Data: asset.Bytes, MimeType: asset.MimeType}
			if err := linkedin.ValidateVideo(vid); err != nil {
				return nil, nil, nil, noop, domain.WrapPreflightRefusal(fmt.Errorf("creative asset %s: %w", assetID, err))
			}
			if videos == nil {
				videos = map[string]linkedin.VideoUpload{}
			}
			videos[assetID] = vid
			continue
		}
		if asset.MimeType == model.MimeTypeMP4 {
			if cfg.Format == linkedin.FormatText || cfg.Format == linkedin.FormatCarousel {
				return nil, nil, nil, noop, domain.PreflightRefusalf("linkedInConfig.%s name creative asset %s as imageAssetId, but it is a video; a %s image is a PNG or JPEG", field, assetID, strings.TrimSuffix(adKind, "s"))
			}
			return nil, nil, nil, noop, domain.PreflightRefusalf("linkedInConfig.variants name creative asset %s as imageAssetId, but it is a video; name it as videoAssetId", assetID)
		}
		// A PDF document (#665) is never an image: it is named only by documentAssetId.
		if !model.IsImageMimeType(asset.MimeType) {
			return nil, nil, nil, noop, domain.PreflightRefusalf("linkedInConfig.%s name creative asset %s as imageAssetId, but it is %s; an image is a PNG or JPEG", field, assetID, model.AssetKindPhrase(asset.MimeType))
		}
		img := linkedin.ImageUpload{Data: asset.Bytes, MimeType: asset.MimeType}
		if err := linkedin.ValidateImageForFormat(cfg.Format, img); err != nil {
			// Size, shape and format only (ValidateImage renders the recorded MIME through
			// domain.CallerValue): operator-safe, and raised before any LinkedIn request.
			return nil, nil, nil, noop, domain.WrapPreflightRefusal(fmt.Errorf("creative asset %s: %w", assetID, err))
		}
		if images == nil {
			images = map[string]linkedin.ImageUpload{}
		}
		images[assetID] = img
	}
	succeeded = true
	return images, videos, thumbnails, release, nil
}
